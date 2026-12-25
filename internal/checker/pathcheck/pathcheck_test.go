package pathcheck

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/interfaces"
)

type pathTestVendor struct {
	interfaces.Vendor
	addr string
}

func (v pathTestVendor) Build(map[string]interface{}) interfaces.Vendor { return v }

func (v pathTestVendor) DialTCP(ctx context.Context, _ string, _ interfaces.RequestOptionsNetwork) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", v.addr)
}

func TestVerifyRejectsHTTP500(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(status)
		}))
		v := pathTestVendor{addr: s.Listener.Addr().String()}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res := Verify(ctx, []client.Node{{ID: "node-a"}}, v, Config{
			URL:         s.URL,
			TimeoutMS:   1000,
			Concurrency: 1,
			Attempts:    1,
		})
		cancel()
		s.Close()
		got := res["node-a"]
		if status == http.StatusOK && (!got.OK || got.LatencyMS < 0) {
			t.Fatalf("200 must pass verification: %+v", got)
		}
		if status == http.StatusInternalServerError && (got.OK || got.LatencyMS >= 0) {
			t.Fatalf("500 must fail verification: %+v", got)
		}
	}
}
