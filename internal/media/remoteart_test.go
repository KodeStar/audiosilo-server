package media

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

type artRoundTrip func(*http.Request) (*http.Response, error)

func (f artRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestArtFetcherTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 5 * time.Second
		slow := artRoundTrip(func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(2 * budget):
				return nil, errors.New("fetch ran past its deadline")
			}
		})
		fetcher := NewArtFetcher(slow, budget, "AudioSilo/test")
		start := time.Now()
		_, err := fetcher.Fetch(t.Context(), "https://art.example/cover", 1024)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != budget {
			t.Fatalf("fetch ended after %v with %v", time.Since(start), err)
		}
	})
}

// A host fetcher asks nothing of a URL off its host or not https, and ends a
// redirect anywhere else, a downgrade to http on the same host included; a
// redirect that stays on the host is followed.
func TestHostArtFetcherStaysOnItsHost(t *testing.T) {
	t.Parallel()
	var asked []string
	rt := artRoundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		h := http.Header{}
		switch r.URL.Path {
		case "/off":
			h.Set("Location", "https://evil.example/x.webp")
		case "/down":
			h.Set("Location", "http://assets.example/x.webp")
		case "/sub":
			h.Set("Location", "https://cdn.assets.example/x.webp")
		case "/stay":
			h.Set("Location", "https://assets.example/ok.webp")
		default:
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: http.NoBody, Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusFound, Header: h, Body: http.NoBody, Request: r}, nil
	})
	f := NewHostArtFetcher(rt, time.Second, "", "assets.example")
	for _, raw := range []string{"https://evil.example/a.webp", "http://assets.example/a.webp",
		"https://assets.example:8443/a.webp", "https://sub.assets.example/a.webp", "https://user@assets.example/a.webp"} {
		if _, err := f.Fetch(t.Context(), raw, 1024); !errors.Is(err, ErrArtURL) {
			t.Errorf("Fetch(%s) = %v, want ErrArtURL", raw, err)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("URLs off the host were asked: %v", asked)
	}
	for _, path := range []string{"/off", "/down", "/sub"} {
		if _, err := f.Fetch(t.Context(), "https://assets.example"+path, 1024); !errors.Is(err, ErrArtURL) {
			t.Errorf("a redirect from %s = %v, want ErrArtURL", path, err)
		}
	}
	for _, u := range asked {
		if u != "https://assets.example/off" && u != "https://assets.example/down" && u != "https://assets.example/sub" {
			t.Fatalf("a redirect off the host was followed: %v", asked)
		}
	}
	asked = nil
	if _, err := f.Fetch(t.Context(), "https://assets.example/stay", 1024); err != nil {
		t.Fatalf("a redirect on the host: %v", err)
	}
	if len(asked) != 2 || asked[1] != "https://assets.example/ok.webp" {
		t.Fatalf("asked %v, want the redirect followed on the host", asked)
	}
}

// A host fetcher without a host is a programming error, never an unrestricted
// fetcher.
func TestHostArtFetcherNeedsAHost(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("NewHostArtFetcher with no host did not panic")
		}
	}()
	NewHostArtFetcher(artRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("asked") }), time.Second, "", "")
}
