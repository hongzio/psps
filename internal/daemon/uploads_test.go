package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hongzio/psps/internal/api"
	"github.com/hongzio/psps/internal/driver"
)

// How much of a message has come is told as it comes, not once it is in.
func TestAnUploadIsToldOfAsItComes(t *testing.T) {
	e := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, stop := e.daemon()
	defer stop()
	a, err := m.CreateAgent(ctx, api.CreateAgent{Isolation: "dev", Kind: driver.Codex})
	if err != nil {
		t.Fatal(err)
	}
	_, sock := serveAPI(t, m)
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://psps/v1/changes", nil)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	said := make(chan upload, 200)
	hello := make(chan struct{})
	go func() {
		br := bufio.NewReader(resp.Body)
		var ev string
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				if ev = name; ev == "hello" {
					close(hello)
				}
			} else if data, ok := strings.CutPrefix(line, "data: "); ok && ev == "upload" {
				var u upload
				json.Unmarshal([]byte(data), &u)
				said <- u
			}
		}
	}()
	<-hello
	until := func(percent int) {
		t.Helper()
		for {
			select {
			case u := <-said:
				if u.Key != "k1" || u.Percent > percent {
					t.Fatalf("told %+v, want k1 up to %d", u, percent)
				}
				if u.Percent == percent {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("not told of %d%%", percent)
			}
		}
	}

	body := `{"key":"k1","text":"` + strings.Repeat("x", 100_000) + `"}`
	pr, pw := io.Pipe()
	post, _ := http.NewRequestWithContext(ctx, "POST", "http://psps/v1/agents/"+a.ID+"/messages?key=k1", pr)
	post.ContentLength = int64(len(body))
	done := make(chan error, 1)
	go func() {
		res, err := hc.Do(post)
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("POST: %s", res.Status)
			}
		}
		done <- err
	}()
	half := len(body)/2 + 1
	io.WriteString(pw, body[:half])
	until(50)
	io.WriteString(pw, body[half:])
	pw.Close()
	until(100)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
