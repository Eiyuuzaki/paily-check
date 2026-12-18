package vendor

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"testing"

	"github.com/metacubex/mihomo/adapter"
	"github.com/openpaily/paily-check/internal/interfaces"
)

func TestWireGuardTypeStringMismatch(t *testing.T) {
	// Derive deterministic fixture keys locally; no deployed key material.
	fixtureKey := func(fill byte) *ecdh.PrivateKey {
		t.Helper()
		k, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{fill}, 32))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	localKey := base64.StdEncoding.EncodeToString(fixtureKey(1).Bytes())
	peerKey := base64.StdEncoding.EncodeToString(fixtureKey(2).PublicKey().Bytes())
	raw := map[string]interface{}{
		"name": "WARP-CF", "type": "wireguard",
		"server": "peer.example.invalid", "port": 2408,
		"private-key": localKey,
		"public-key":  peerKey,
		"ip": "192.0.2.1", "mtu": 1280,
		"allowed-ips": []interface{}{"0.0.0.0/0", "::/0"},
	}
	p, err := adapter.ParseProxy(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ts := p.Type().String()
	t.Logf("mihomo Type().String() = %q", ts)
	parsed := interfaces.Parse(ts)
	t.Logf("interfaces.Parse(%q) = %q (Invalid=%q)", ts, parsed, interfaces.ProxyInvalid)
	if parsed == interfaces.ProxyInvalid {
		t.Fatalf("MISMATCH: mihomo reports %q but interfaces has no match -> Build returns NotReady", ts)
	}
}
