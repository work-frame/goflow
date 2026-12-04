package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/work-frame/goflow/internal/egress"
)

// BenchmarkDeliver is one webhook delivery (Task 93): sign the body, POST
// it over TLS to a receiver on this machine that answers 204, read the
// answer, record the attempt (in memory here, not in PostgreSQL). It runs
// apart from the capacity test because that test's API can't deliver to
// this machine: the production client refuses private addresses (SSRF,
// Task 64), and the test client used here exists only inside tests.
//
//	go test ./internal/webhook -run '^$' -bench Deliver -benchtime 3s
//	go test ./internal/webhook -run '^$' -bench Deliver -cpu 1,2,4
//
// A laptop measurement of GoFlow's own cost per delivery, with a receiver
// that answers at once: not what a real receiver across the internet costs.
func BenchmarkDeliver(b *testing.B) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	b.Cleanup(srv.Close)
	c := egress.NewTestClient(b, egress.TestOptions{
		Allow:   []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Hosts:   map[string]netip.AddrPort{"example.com": netip.MustParseAddrPort(srv.Listener.Addr().String())},
		RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
	})
	d := &Deliverer{Client: c, Secrets: fakeSecrets{secrets: []string{secret}}, Attempts: &recorded{}}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := d.Handle(ctx, run("https://example.com/hook")); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "deliveries/s")
}
