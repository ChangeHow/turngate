package gateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

func diagnosticText(g *gateway) string {
	g.stats.catchUp(context.Background())
	var out bytes.Buffer
	g.events.flush(log.New(&out, "", 0))
	return out.String()
}

func TestTunnelDiagnosticsCountConnectionsNotRequests(t *testing.T) {
	g := benchGateway(t, "")
	s := httptest.NewUnstartedServer(g)
	s.Config.ConnState = g.ConnState
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	defer s.Close()
	for range 2 {
		r, err := http.NewRequestWithContext(t.Context(), "GET", s.URL+"/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+benchKey)
		res, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("health = %d", res.StatusCode)
		}
	}
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "GET /private HTTP/1.0\r\n\r\n")
	io.Copy(io.Discard, conn)
	conn.Close()
	s.Close()
	text := diagnosticText(g)
	if !strings.Contains(text, "event=relay_first_http vendor=- status=0 count=1 ") ||
		!strings.Contains(text, "event=relay_tls_failed vendor=- status=0 count=1 ") ||
		strings.Contains(text, "private") || strings.Contains(text, "127.0.0.1") || strings.Contains(text, benchKey) {
		t.Fatalf("unexpected tunnel diagnostics: %s", text)
	}
}

func TestInterruptedUploadDoesNotBill(t *testing.T) {
	g := benchGateway(t, "")
	const partial = `{"model":"fixture","input":"private-prompt`
	body := io.MultiReader(strings.NewReader(partial), iotest.ErrReader(io.ErrUnexpectedEOF))
	req := httptest.NewRequest("POST", "https://host.test/v1/chat/completions", body)
	req.Header.Set("Authorization", "Bearer "+benchKey)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	text := diagnosticText(g)
	if w.Code != 400 || len(g.stats.days) != 0 || !strings.Contains(text, "event=upload_interrupted") ||
		!strings.Contains(text, fmt.Sprintf("via=relay stage=upload upload_bytes=%d ", len(partial))) ||
		strings.Contains(text, "private") || strings.Contains(text, benchKey) {
		t.Fatalf("unexpected partial upload accounting: %d %s", w.Code, text)
	}
}

func TestInterruptedTransferDiagnostics(t *testing.T) {
	const partial = "data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n"
	for _, tc := range []struct {
		name, event, stage string
		body               io.Reader
	}{
		{"missing terminal", "interrupted", "missing_terminal", strings.NewReader(partial)},
		{"vendor timeout", "timeout", "read_timeout", io.MultiReader(strings.NewReader(partial), iotest.ErrReader(context.DeadlineExceeded))},
		{"device write", "interrupted", "write", strings.NewReader(partial + "data: [DONE]\n\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := fixtureGatewayForModel(t, "https://fixture.test", "deepseek-v4-pro-private")
			g.client.Transport = fixtureHTTP(func(*http.Request) *http.Response {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(tc.body)}
			})
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4-pro-private","stream":true}`))
			r.Header.Set("Authorization", "Bearer "+benchKey)
			var w http.ResponseWriter = httptest.NewRecorder()
			if tc.stage == "write" {
				w = brokenWriter{httptest.NewRecorder()}
			}
			func() {
				defer func() {
					if recover() != http.ErrAbortHandler {
						t.Fatal("expected HTTP stream abort")
					}
				}()
				g.ServeHTTP(w, r)
			}()
			text := diagnosticText(g)
			if !strings.Contains(text, "event="+tc.event+" vendor=deepseek status=200 count=1 ") ||
				!strings.Contains(text, "model=custom tier=standard format=sse_fallback stage="+tc.stage) ||
				!strings.Contains(text, "measured=1 input=5 output=2 cached=0 cache_reported=0 cache_key_present=0") ||
				strings.Contains(text, "private") || strings.Contains(text, "first_event_count=") != (tc.stage != "write") {
				t.Fatalf("unexpected diagnostics: %s", text)
			}
			day := today()
			rows, _, err := readDay(g.stats.path+".d", day, g.stats.days[day])
			if err != nil || len(rows) != 1 || rows[0].Model != "deepseek-v4-pro-private" || rows[0].Interrupted != 1 || rows[0].Failures != 1 ||
				rows[0].Measured != 1 || rows[0].Input != 5 || rows[0].Output != 2 {
				t.Fatalf("interrupted usage not preserved: %+v %v", rows, err)
			}
		})
	}
}

type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
