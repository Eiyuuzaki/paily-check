package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const apiBodyTimeout = 7 * time.Minute

// maxCoreBodyLimit bounds a single response body from core. Node lists can be
// large, but an unbounded response must fail rather than OOM the checker or
// decode a valid-looking prefix of an oversized body.
var maxCoreBodyLimit int64 = 128 << 20

func readCoreBody(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("client: response exceeds %d bytes", limit)
	}
	return b, nil
}

// ---------------------------------------------------------------------------
// Domain types
// ---------------------------------------------------------------------------

// Node is a proxy node returned by GET /api/v1/check/nodes.
type Node struct {
	ID       string                 `json:"id"`
	Hash     string                 `json:"hash"`
	Server   string                 `json:"server"`
	Protocol string                 `json:"protocol"`
	Raw      map[string]interface{} `json:"raw"`
	ProbeRaw map[string]interface{} `json:"-"` // selected dialing snapshot for this check cycle
	// NeedsSpeed is core's decision on whether this node's throughput reading is
	// stale enough to measure again. Core owns the policy (refresh interval and,
	// later, distribution awareness); the checker only honours the flag.
	//
	// A pointer, not a bool: an absent field must mean "measure" so that a core
	// predating this field cannot silently switch the speed phase off.
	NeedsSpeed *bool `json:"needs_speed"`
}

// InitialResult carries the outcome of the initial latency check.
// LatencyMS == -1 means every ping attempt timed out.
type InitialResult struct {
	LatencyMS  int    `json:"latency_ms"`
	FailReason string `json:"fail_reason,omitempty"`
}

// DeepResult carries the outcome of the detailed checks.
// SpeedKbps is a pointer so it is omitted from JSON when the speed test is
// disabled (nil pointer → omitempty).
type DeepResult struct {
	AvgLatencyMS int             `json:"avg_latency_ms"`
	JitterMS     int             `json:"jitter_ms"`
	SpeedKbps    *int            `json:"speed_kbps,omitempty"`
	Region       string          `json:"region,omitempty"`
	RegionSource string          `json:"region_source,omitempty"`
	Streaming    map[string]bool `json:"streaming,omitempty"`
	Metadata     map[string]any  `json:"metadata,omitempty"`
}

// CheckResult is one entry in the POST /api/v1/check/results payload.
// Deep is omitted when the node failed the initial latency check.
type CheckResult struct {
	CheckedAt time.Time              `json:"checked_at,omitzero"`
	NodeID    string                 `json:"node_id"`
	Initial   InitialResult          `json:"initial"`
	Deep      *DeepResult            `json:"deep,omitempty"`
	ECH       *ECHAssessment         `json:"-"`
	ProbeRaw  map[string]interface{} `json:"-"`
}

// ---------------------------------------------------------------------------
// API wire types
// ---------------------------------------------------------------------------

type checkNodesResponse struct {
	Nodes []Node `json:"nodes"`
}

type checkResultsRequest struct {
	Results []CheckResult `json:"results"`
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

// Client communicates with the core API over HTTP.
// All requests carry Authorization: Bearer <Secret>.
type Client struct {
	baseURL string
	secret  string
	http    *http.Client
}

// New creates a Client and validates the core API base URL.
func New(baseURL, secret string) (*Client, error) {
	parsed, err := url.ParseRequestURI(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("client: invalid base URL %q", baseURL)
	}
	return &Client{
		baseURL: parsed.String(),
		secret:  secret,
		http: &http.Client{
			Timeout:       apiBodyTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *Client) endpoint(parts ...string) (string, error) {
	endpoint, err := url.JoinPath(c.baseURL, parts...)
	if err != nil {
		return "", fmt.Errorf("client: join endpoint: %w", err)
	}
	return endpoint, nil
}

// UrgentPending asks paily-core whether an operator queued a recheck.
//
// The queue exists so adding a node or a source does not have to wait for the
// cron tick (nor restart this process, which would re-probe the whole rotation).
// Returning only a count keeps this cheap enough to poll every minute.
func (c *Client) UrgentPending(ctx context.Context) (int, error) {
	endpoint, err := c.endpoint("api", "v1", "check", "pending")
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("client: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("client: GET /api/v1/check/pending: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, statusError(resp.StatusCode)
	}
	var out struct {
		Pending *int `json:"pending"`
	}
	body, err := readCoreBody(resp.Body, maxCoreBodyLimit)
	if err != nil {
		return 0, err
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&out); err != nil {
		return 0, fmt.Errorf("client: decode pending: %w", err)
	}
	if out.Pending == nil || *out.Pending < 0 {
		return 0, fmt.Errorf("client: invalid pending count")
	}
	return *out.Pending, nil
}

// GetNodes fetches all node metadata from paily-core.
// On HTTP or parse error the error is returned and the caller should retry
// on the next cron tick.
func (c *Client) GetNodes(ctx context.Context) ([]Node, error) {
	return c.getNodes(ctx, "", 0)
}

// GetUrgentNodes fetches only the operator-queued nodes.
//
// It is a separate round, not an addition to the rotation: measured 2026-11-22,
// queueing one node into the scheduled round produced a 484-node sweep for a
// single answer. The rotation occupies the first stretch of each two-hour window
// and leaves the rest idle; the queued round runs there.
func (c *Client) GetUrgentNodes(ctx context.Context, runID string, minutes int) ([]Node, error) {
	if runID == "" || minutes < 1 || minutes > 1440 {
		return nil, permanent("invalid urgent lease")
	}
	return c.getNodes(ctx, runID, minutes)
}

func (c *Client) getNodes(ctx context.Context, runID string, minutes int) ([]Node, error) {
	endpoint, err := c.endpoint("api", "v1", "check", "nodes")
	if err == nil && runID != "" {
		endpoint += "?mode=urgent"
	}
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("client: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)
	if runID != "" {
		req.Header.Set("X-Check-Run-Id", runID)
		req.Header.Set("X-Check-Lease-Minutes", strconv.Itoa(minutes))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client: GET /api/v1/check/nodes: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp.StatusCode)
	}

	body, err := readCoreBody(resp.Body, maxCoreBodyLimit)
	if err != nil {
		return nil, err
	}
	var out checkNodesResponse
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&out); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, permanent("invalid node response")
	}
	// ECH injection is deliberately absent from this path (2026-11-15 A/B probe):
	// same node, same minute — a plaintext SNI handshake succeeded (2988ms) while
	// the ech-opts variant died with tls_handshake. Probing asks whether the NODE
	// is alive, not whether the user client's full ECH chain works. The
	// distribution generators still inject ech-opts for clients, and
	// initial/ech.go runs its own A/B assessment before anything is injected.
	//
	// The former injector was removed 2026-11-25: nothing called it, and blind
	// injection against a domain whose HTTPS record carries no ech= value is a
	// hard dial failure in mihomo that marked healthy non-CF nodes dead with a
	// misleading "dns" fail_reason (AGENTS.md 2026-11-12).
	if out.Nodes == nil {
		return nil, permanent("missing nodes list")
	}
	if runID != "" && len(out.Nodes) > 0 && resp.Header.Get("X-Check-Run-Id") != runID {
		return nil, permanent("missing or mismatched urgent lease confirmation")
	}
	return out.Nodes, nil
}

// PostResults uses the same round ID on every transport retry.
func (c *Client) PostResults(ctx context.Context, runID string, urgent bool, results []CheckResult) error {
	payload := checkResultsRequest{Results: results}
	body, err := json.Marshal(payload)
	if err != nil {
		return permanent("invalid measurement payload")
	}

	endpoint, err := c.endpoint("api", "v1", "check", "results")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("client: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Check-Run-Id", runID)
	if urgent {
		req.Header.Set("X-Check-Urgent", "1")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("client: POST /api/v1/check/results: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return statusError(resp.StatusCode)
	}
	if _, err := readCoreBody(resp.Body, maxCoreBodyLimit); err != nil {
		return fmt.Errorf("client: read results response: %w", err)
	}
	return nil
}

// DialRaw returns the raw proxy map to dial for probing.
//
// When a node's raw server is an IPv6 literal but the node also carries an
// IPv4 literal in its Server field (the address actually distributed to
// clients), prefer the IPv4 address. This keeps probing aligned with what
// users connect to and stops CF-anycast nodes from being marked dead just
// because their IPv6 entry is unreachable from this line (2026-11-17).
// The original raw map is never mutated.
func (n Node) DialRaw() map[string]interface{} {
	if n.ProbeRaw != nil {
		return n.ProbeRaw
	}
	raw := n.Raw
	if raw == nil {
		return raw
	}
	rs, _ := raw["server"].(string)
	if !isIPv6Literal(rs) {
		return raw
	}
	ip := net.ParseIP(strings.TrimSpace(n.Server))
	if ip == nil || ip.To4() == nil {
		return raw
	}
	cp := make(map[string]interface{}, len(raw)+1)
	for k, v := range raw {
		cp[k] = v
	}
	cp["server"] = n.Server
	return cp
}

func isIPv6Literal(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	return ip != nil && ip.To4() == nil && ip.To16() != nil
}
