package notify_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/nicholas-fedor/shoutrrr/pkg/types"

	"github.com/trick77/toolkit/notify"
)

// These pin what notify relies on, or works around, in shoutrrr itself, so a
// version bump that changes it fails here rather than in a channel.

func locate(t *testing.T, u string) types.Service {
	t.Helper()
	s, err := notify.Locate(u)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Channel URLs written for containrrr v0.8 (netra's live settings) still
// parse, and each service's ID is our name for it: leveled, hostSecrets,
// placeholderUsers and setting go by the ID. ntfy's scheme=http is
// deprecated, read as disabletls=yes.
func TestForkReadsV08URLs(t *testing.T) {
	urls := map[string]string{
		"smtp":     "smtp://user:pass@mail.example.com:587/?fromaddress=a@example.com&toaddresses=b@example.com,c@example.com&usestarttls=yes",
		"ntfy":     "ntfy://ntfy.example.com/alerts?scheme=http&priority=high",
		"pushover": "pushover://shoutrrr:aTokenToken12345@uUserKey12345678/?devices=phone&priority=1",
		"gotify":   "gotify://gotify.example.com/sub/Abcdefghijklmno",
		"telegram": "telegram://123456789:AAbbCCddEEff@telegram?chats=@channel,-1001234&parsemode=HTML",
		"generic":  "generic+https://hooks.example.com/notify?token=abc",
	}
	for _, name := range notify.Schemes() {
		s, err := notify.Locate(urls[name])
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if id := s.GetID(); id != name {
			t.Errorf("%s: GetID() = %q", name, id)
		}
	}
}

// A URL that skips TLS verification shares one service (and its insecure
// client) across sends: concurrent sends through it, in every service that
// speaks HTTP, keep their own title and body. Run with -race.
func TestForkSharedServiceSendsConcurrently(t *testing.T) {
	numbered := regexp.MustCompile(`(title|body) (\d+)`)
	var (
		mu       sync.Mutex
		requests []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, r.Header.Get("Title")+" "+string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"id":1,"result":{"message_id":1,"chat":{"id":1}}}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	for name, u := range map[string]string{
		"ntfy":     "ntfy://" + host + "/topic?skiptlsverify=yes",
		"gotify":   "gotify://" + host + "/Abcdefghijklmno?skiptlsverify=yes",
		"generic":  "generic+https://" + host + "/hook?skiptlsverify=yes",
		"telegram": "telegram://123456789:AAbbCCddEEff@telegram?chats=1&skiptlsverify=yes&apiurl=" + url.QueryEscape(srv.URL),
	} {
		t.Run(name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()
			c := channels(t, u)
			const n = 8
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					if err := c.Send(fmt.Sprintf("title %d", i), fmt.Sprintf("body %d", i)); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			mu.Lock()
			defer mu.Unlock()
			if len(requests) != n {
				t.Fatalf("server saw %d messages, want %d", len(requests), n)
			}
			for _, req := range requests {
				seen := map[string]string{}
				for _, m := range numbered.FindAllStringSubmatch(req, -1) {
					seen[m[1]] = m[2]
				}
				if seen["body"] == "" || (seen["title"] != "" && seen["title"] != seen["body"]) {
					t.Errorf("crossed: %q", req)
				}
			}
		})
	}
}

// v0.8's transport errors quoted the request URL, a token in its path. The
// fork cuts it to scheme and host; notify scrubs regardless.
func TestForkErrorsOmitTheURL(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	addr := gone.URL
	gone.Close()
	for name, u := range map[string]string{
		"generic":  "generic+" + addr + "/bot123456:SECRETTOKEN/send?apikey=hunter2hunter2",
		"telegram": "telegram://123456:SECRETTOKEN@telegram?chats=1&apiurl=" + url.QueryEscape(addr),
	} {
		s := locate(t, u)
		err := s.(types.ContextSender).SendContext(context.Background(), "b", &types.Params{})
		if err == nil {
			t.Fatalf("%s: a closed port accepted the message", name)
		}
		t.Logf("%s: %v", name, err)
		for _, secret := range []string{"SECRETTOKEN", "hunter2hunter2"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the raw error quotes %q: %v", name, secret, err)
			}
		}
	}
}
