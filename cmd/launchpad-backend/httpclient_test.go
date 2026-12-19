package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPClientRedirects(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		otherHits.Add(1)
	}))
	defer other.Close()

	var gotKey string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/cross":
			http.Redirect(w, r, other.URL+"/final", http.StatusTemporaryRedirect)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
		case "/final":
			gotKey = r.Header.Get("X-API-KEY")
		}
	}))
	defer origin.Close()

	client := newHTTPClient(time.Second)
	get := func(path string) error {
		req, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-KEY", "secret")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	if err := get("/same"); err != nil || gotKey != "secret" {
		t.Errorf("same-origin redirect: err %v, key %q", err, gotKey)
	}
	if err := get("/cross"); !errors.Is(err, errCrossOriginRedirect) {
		t.Errorf("cross-origin redirect: err %v, want errCrossOriginRedirect", err)
	}
	if n := otherHits.Load(); n != 0 {
		t.Errorf("other origin got %d requests", n)
	}
	if err := get("/loop"); err == nil {
		t.Error("redirect loop: no error")
	}
}
