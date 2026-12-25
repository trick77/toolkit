package notify_test

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nicholas-fedor/shoutrrr/pkg/types"

	"github.com/trick77/toolkit/notify"
)

func TestChannelsRejectBadURLWithoutQuotingIt(t *testing.T) {
	_, err := notify.NewChannels([]string{"smtp://user:s3cret@mail:587/?to=a@b&from=c@d", "nope://x:topsecret@y"})
	if err == nil {
		t.Fatal("a bad URL was accepted")
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Errorf("the error leaks a credential: %v", err)
	}
	if err.Error() != "channel 2 (nope): unsupported service" {
		t.Errorf("err = %q, want it to name the entry and nothing more", err)
	}
	if _, err := notify.NewChannels([]string{"no-scheme"}); err == nil || !strings.Contains(err.Error(), "no scheme") {
		t.Errorf("a schemeless entry: %v", err)
	}
	// A port net/url refuses: its parse error would quote it.
	_, err = notify.NewChannels([]string{"generic+http://x:p4ssw0rd/"})
	if err == nil || strings.Contains(err.Error(), "p4ssw0rd") {
		t.Errorf("an unparsable URL: %v", err)
	}
}

func TestUnsupportedServices(t *testing.T) {
	for in, want := range map[string]string{
		"mqtt://u:s3cretpw@broker:1883/topic":    "channel 1 (mqtt): unsupported service",
		"mqtts://u:s3cretpw@broker/topic":        "channel 1 (mqtts): unsupported service",
		"xmpp://u:s3cretpw@example.com?to=a@b.c": "channel 1 (xmpp): unsupported service",
		"logger://":                              "channel 1 (logger): unsupported service",
		"discord://s3cretpw@123456789012345678":  "channel 1 (discord): unsupported service",
		"matrix://u:s3cretpw@example.com/":       "channel 1 (matrix): unsupported service",
		"nope://x:s3cretpw@y":                    "channel 1 (nope): unsupported service",
		"ntfy+https://s3cretpw@ntfy.sh/t":        "channel 1 (ntfy+https): invalid URL", // no custom form
		"ntfy://ntfy.sh/t?s3cretpw#":             "channel 1 (ntfy): invalid URL",       // the "#" would vanish
		"ntfy://ntfy.sh/t?token=s3cret#pw":       "channel 1 (ntfy): invalid URL",       // and what follows it
	} {
		_, err := notify.NewChannels([]string{in})
		if err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", in, err, want)
		}
	}
	schemes := notify.Schemes()
	if !slices.Equal(schemes, []string{"generic", "gotify", "ntfy", "pushover", "smtp", "telegram"}) {
		t.Errorf("Schemes() = %q", schemes)
	}
	if _, err := notify.NewChannels([]string{"NTFY://ntfy.example.com/topic"}); err != nil {
		t.Errorf("an upper-case scheme: %v", err)
	}
}

func TestScheme(t *testing.T) {
	for in, want := range map[string]string{
		"smtp://u:p@mail:587/":        "smtp",
		"Generic+HTTPS://x/hook":      "generic+https",
		"ntfy://ntfy.sh/topic":        "ntfy",
		"no-scheme":                   "no scheme",
		"":                            "no scheme",
		"tok:s3cret@host://x":         "invalid scheme",
		"https token://x":             "invalid scheme",
		"://x":                        "invalid scheme",
		"telegram://123:ABC@telegram": "telegram",
	} {
		if got := notify.Scheme(in); got != want {
			t.Errorf("Scheme(%q) = %q, want %q", in, got, want)
		}
	}
}

func hook(s *httptest.Server) string { return "generic+" + s.URL + "/hook" }

func ntfyURL(s *httptest.Server, query string) string {
	return "ntfy://" + strings.TrimPrefix(s.URL, "http://") + "/topic?scheme=http" + query
}

func TestChannelsSend(t *testing.T) {
	var hits atomic.Int32
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()

	all, err := notify.NewChannels([]string{hook(ok)})
	if err != nil {
		t.Fatal(err)
	}
	if err := all.Send("t", "b"); err != nil {
		t.Errorf("send: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("webhook hit %d times", hits.Load())
	}

	some, err := notify.NewChannels([]string{hook(ok), hook(down)})
	if err != nil {
		t.Fatal(err)
	}
	if got := some.Labels(); len(got) != 2 || got[0] != "channel 1 (generic+http)" || got[1] != "channel 2 (generic+http)" {
		t.Errorf("labels = %q", got)
	}
	err = some.Send("t", "b")
	var sendErr *notify.SendError
	if !errors.As(err, &sendErr) || !sendErr.Partial ||
		len(sendErr.Failed) != 1 || sendErr.Failed[0] != "channel 2 (generic+http)" {
		t.Errorf("one of two failing: %v, want a partial SendError naming channel 2", err)
	}
	if err != nil && !strings.Contains(err.Error(), "channel 2 (generic+http)") {
		t.Errorf("the failure does not name its channel: %v", err)
	}

	none, err := notify.NewChannels([]string{hook(down)})
	if err != nil {
		t.Fatal(err)
	}
	err = none.Send("t", "b")
	if !errors.As(err, &sendErr) || sendErr.Partial || len(sendErr.Failed) != 1 {
		t.Errorf("all failing: %v, want a SendError that is not partial", err)
	}
}

func TestNilChannels(t *testing.T) {
	var none *notify.Channels
	if got := none.Labels(); got == nil || len(got) != 0 {
		t.Errorf("labels = %#v, want empty", got)
	}
	if none.Timeout() != notify.SendTimeout {
		t.Errorf("timeout = %v", none.Timeout())
	}
	out, done := none.Deliver(context.Background(), "t", "b")
	if len(out) != 0 {
		t.Errorf("nil channels delivered %+v", out)
	}
	<-done
}

// Several messages through one channel at once share no service state: each
// request carries its own title. ntfy: one of the services that, in v0.8,
// wrote the params into its own config.
func TestChannelsConcurrentSendsKeepTheirTitles(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies = map[string]string{}
	)
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies[string(b)] = r.Header.Get("Title")
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer ok.Close()
	c, err := notify.NewChannels([]string{ntfyURL(ok, "")})
	if err != nil {
		t.Fatal(err)
	}
	const n = 16
	done := make(chan error, n)
	for i := range n {
		go func() { done <- c.Send(fmt.Sprintf("title %d", i), fmt.Sprintf("body %d", i)) }()
	}
	for range n {
		if err := <-done; err != nil {
			t.Errorf("send: %v", err)
		}
	}
	if len(bodies) != n {
		t.Fatalf("server saw %d messages, want %d", len(bodies), n)
	}
	for body, title := range bodies {
		if strings.TrimPrefix(body, "body ") != strings.TrimPrefix(title, "title ") {
			t.Errorf("%q went out titled %q", body, title)
		}
	}
}

// sendGuard is how long a cancelled send may take to end. Under shoutrrr's own
// bound on a send without a deadline: past it, a send that never saw the
// context ends too, and passes for one that did.
const sendGuard = types.DefaultSendTimeout * 4 / 5

// hanging answers nothing until release closes or the client goes away;
// arrived gets one value per request.
func hanging(t *testing.T) (srv *httptest.Server, arrived chan struct{}, release chan struct{}) {
	arrived = make(chan struct{}, 8)
	release = make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		srv.Close()
	})
	return srv, arrived, release
}

// The fork's services take the context: a caller that goes away cancels the
// send itself, and done closes while the server still holds the request.
func TestChannelsDeliverCancelsWithContext(t *testing.T) {
	srv, arrived, _ := hanging(t)
	c, err := notify.NewChannels([]string{hook(srv)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-arrived
		cancel()
	}()
	out, done := c.Deliver(ctx, "t", "b")
	if len(out) != 1 || out[0].Err == nil || out[0].Err.Error() != "cancelled: context canceled" {
		t.Fatalf("deliveries = %+v, want the one channel cancelled", out)
	}
	select {
	case <-done:
	case <-time.After(sendGuard):
		t.Fatal("the send outlived its cancelled context")
	}
}

// A channel that never answers is a timeout, and the send ends with it.
func TestChannelsTimeout(t *testing.T) {
	srv, _, _ := hanging(t)
	slow, err := notify.NewChannels([]string{hook(srv)})
	if err != nil {
		t.Fatal(err)
	}
	slow.SetTimeout(100 * time.Millisecond)
	if slow.Timeout() != 100*time.Millisecond {
		t.Errorf("timeout = %v", slow.Timeout())
	}
	var (
		out       []notify.Delivery
		done      <-chan struct{}
		delivered = make(chan struct{})
	)
	go func() {
		out, done = slow.Deliver(context.Background(), "t", "b")
		close(delivered)
	}()
	select {
	case <-delivered:
	case <-time.After(notify.SendTimeout * 2 / 3): // under the bound SetTimeout replaced
		t.Fatal("Deliver still waiting on a hanging channel")
	}
	if len(out) != 1 || out[0].Err == nil || out[0].Err.Error() != "timed out after 100ms" {
		t.Errorf("hanging channel: %+v", out)
	}
	select {
	case <-done:
	case <-time.After(sendGuard):
		t.Fatal("the send outlived its timeout")
	}

	err = slow.Send("t", "b")
	if err == nil || err.Error() != "channel 1 (generic+http): timed out after 100ms" {
		t.Errorf("Send on a hanging channel: %v", err)
	}
}

// What reaches the log carries no credential from the URL, in either
// spelling, whether the transport or the server quotes it.
func TestChannelsScrub(t *testing.T) {
	// Nothing listens here: v0.8's transport error quoted the URL, token and all.
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := gone.URL
	gone.Close()
	leaky, err := notify.NewChannels([]string{"generic+" + addr + "/bot123456:SECRETTOKEN/send?apikey=hunter2hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	err = leaky.Send("t", "b")
	if err == nil {
		t.Fatal("a closed port accepted the message")
	}
	for _, secret := range []string{"SECRETTOKEN", "hunter2hunter2"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error leaks %q: %v", secret, err)
		}
	}

	// A server that echoes the credential, raw and path-escaped.
	const password = "pa ss wörd/x"
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, p, _ := r.BasicAuth()
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 40101, "http": 401, "error": "bad password " + p + " (" + url.PathEscape(p) + ")",
		})
	}))
	defer echo.Close()
	u := "ntfy://user:" + url.PathEscape(password) + "@" + strings.TrimPrefix(echo.URL, "http://") + "/topic?scheme=http"
	c, err := notify.NewChannels([]string{u})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Send("t", "b")
	if err == nil {
		t.Fatal("a refused password was accepted")
	}
	if !strings.Contains(err.Error(), "bad password *** (***)") {
		t.Errorf("err = %v, want both spellings scrubbed", err)
	}
}

func TestSeverity(t *testing.T) {
	type seen struct{ priority, body string }
	record := func(reply string) (*httptest.Server, chan seen) {
		got := make(chan seen, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got <- seen{r.Header.Get("Priority"), string(b)}
			_, _ = w.Write([]byte(reply))
		}))
		t.Cleanup(srv.Close)
		return srv, got
	}
	send := func(t *testing.T, u string, sev notify.Severity) {
		t.Helper()
		c, err := notify.NewChannels([]string{u})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.SendMessage(notify.Message{Title: "t", Body: "b", Severity: sev}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("ntfy", func(t *testing.T) {
		srv, got := record(`{"id":"x"}`)
		for sev, want := range map[notify.Severity]string{
			"": "default", notify.Normal: "default", "bogus": "default",
			notify.Low: "low", notify.High: "max",
		} {
			send(t, ntfyURL(srv, ""), sev)
			if p := (<-got).priority; !strings.EqualFold(p, want) {
				t.Errorf("%q: Priority = %q, want %q", sev, p, want)
			}
		}
		// The URL's own priority wins.
		send(t, ntfyURL(srv, "&priority=min"), notify.High)
		if p := (<-got).priority; !strings.EqualFold(p, "min") {
			t.Errorf("URL priority min, High: Priority = %q", p)
		}
	})

	t.Run("gotify", func(t *testing.T) {
		srv, got := record(`{"id":1}`)
		u := "gotify://" + strings.TrimPrefix(srv.URL, "http://") + "/Abcdefghijklmno?disabletls=yes"
		for sev, want := range map[notify.Severity]float64{notify.Normal: 0, notify.Low: 2, notify.High: 8} {
			send(t, u, sev)
			var body struct {
				Priority float64 `json:"priority"`
			}
			if err := json.Unmarshal([]byte((<-got).body), &body); err != nil {
				t.Fatal(err)
			}
			if body.Priority != want {
				t.Errorf("%q: priority = %v, want %v", sev, body.Priority, want)
			}
		}
	})

	// Elsewhere the severity changes nothing: generic would put it in its body.
	t.Run("generic", func(t *testing.T) {
		srv, got := record("")
		send(t, hook(srv), notify.Normal)
		normal := (<-got).body
		send(t, hook(srv), notify.High)
		if high := (<-got).body; high != normal {
			t.Errorf("High changed the webhook body: %q, Normal sent %q", high, normal)
		}
	})
}

// A channel that skips TLS verification keeps one client: its sends reuse
// one connection instead of leaving a transport behind each.
// A repeated key counts by its first value, as the fork reads it.
func TestInsecureChannelReusesItsConnection(t *testing.T) {
	for _, query := range []string{"skiptlsverify=yes", "skiptlsverify=yes&skiptlsverify=no"} {
		var conns atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"x"}`))
		}))
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
		srv.StartTLS()
		c, err := notify.NewChannels([]string{"ntfy://" + strings.TrimPrefix(srv.URL, "https://") + "/topic?" + query})
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := c.Send("t", "b"); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		if n := conns.Load(); n != 1 {
			t.Errorf("%s: 5 sends opened %d connections", query, n)
		}
		srv.Close()
	}
}

// A SendError compares and matches itself.
func TestSendErrorCompares(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()
	c, err := notify.NewChannels([]string{hook(down), hook(down)})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Send("t", "b")
	var sendErr *notify.SendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("err = %v", err)
	}
	inner := sendErr.Err
	seen := map[error]bool{inner: true} // panics for an uncomparable error
	if !seen[sendErr.Err] || !errors.Is(err, inner) || !errors.Is(inner, inner) {
		t.Error("SendError.Err does not compare")
	}
	if errs := inner.(interface{ Unwrap() []error }).Unwrap(); len(errs) != 2 {
		t.Errorf("unwraps to %d errors", len(errs))
	}
}

// A server's error text is one line in the log, scrubbed in its JSON and
// Basic auth spellings too, and the channels' errors are joined on it.
func TestSendErrorIsOneLine(t *testing.T) {
	const password = `pa"ss<wo\rd`
	basic := base64.StdEncoding.EncodeToString([]byte("bob:" + password))
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		htmlEscaped := `pa\"ss\` + `u003cwo\\rd`
		msg := "bad " + htmlEscaped + " | " + `pa\"ss<wo\\rd` + " | Basic " + basic + "\r\nFAKE: forged line\U00002028x"
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 40101, "http": 401, "error": msg})
	}))
	defer echo.Close()
	u := "ntfy://bob:" + url.PathEscape(password) + "@" + strings.TrimPrefix(echo.URL, "http://") + "/topic?scheme=http"
	c, err := notify.NewChannels([]string{u, u})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Send("t", "b")
	var sendErr *notify.SendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\r\n\U00002028") || !strings.Contains(msg, "; channel 2") {
		t.Errorf("not one line: %q", msg)
	}
	for _, leak := range []string{"pa", basic} {
		if strings.Contains(msg, leak) {
			t.Errorf("%q survived in %q", leak, msg)
		}
	}
	if errs := sendErr.Err.(interface{ Unwrap() []error }).Unwrap(); len(errs) != 2 {
		t.Errorf("unwraps to %d errors", len(errs))
	}
}

// An empty title leaves the URL's own; a set one replaces it.
func TestTitleFromURL(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Title")
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer srv.Close()
	c, err := notify.NewChannels([]string{ntfyURL(srv, "&title=FromURL")})
	if err != nil {
		t.Fatal(err)
	}
	for title, want := range map[string]string{"": "FromURL", "Mine": "Mine"} {
		if err := c.Send(title, "b"); err != nil {
			t.Fatal(err)
		}
		if h := <-got; h != want {
			t.Errorf("title %q: Title = %q, want %q", title, h, want)
		}
	}
}

// A send that failed on a deadline of its own before the wait ended keeps
// its error; one that ended with the wait reads as the wait's end.
func TestReport(t *testing.T) {
	wrapped := fmt.Errorf("client timeout: %w", context.DeadlineExceeded)
	for _, tc := range []struct {
		err             error
		answered, early bool
		stopped, want   string
	}{
		{nil, false, false, "timed out after 1s", "timed out after 1s"},
		{nil, true, true, "timed out after 1s", ""},
		{wrapped, true, true, "timed out after 1s", wrapped.Error()},
		{wrapped, true, false, "timed out after 1s", "timed out after 1s"},
		{wrapped, true, true, "", wrapped.Error()},
		{errors.New("a\r\nb"), true, true, "", "a  b"},
	} {
		if got := notify.Report(tc.err, tc.answered, tc.early, tc.stopped); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestSetTimeout(t *testing.T) {
	var none *notify.Channels
	none.SetTimeout(time.Second) // nil-safe
	c, err := notify.NewChannels(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{0, -time.Second} {
		c.SetTimeout(d)
		if c.Timeout() != notify.SendTimeout {
			t.Errorf("SetTimeout(%v): %v", d, c.Timeout())
		}
	}
}
