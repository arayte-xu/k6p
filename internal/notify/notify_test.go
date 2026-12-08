package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPayloadFormats(t *testing.T) {
	cases := map[string]string{
		"feishu":   "msg_type",
		"dingtalk": "msgtype",
		"wecom":    "msgtype",
		"":         "text",
	}
	for format, key := range cases {
		n := &Notifier{URL: "http://x", Format: format}
		raw, err := n.Payload("hi")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"`+key+`"`) {
			t.Errorf("format %q payload missing %q: %s", format, key, raw)
		}
	}
}

func TestDisabledWhenNoURL(t *testing.T) {
	if (&Notifier{}).Enabled() {
		t.Fatal("empty URL should be disabled")
	}
}

func TestSendPostsJSON(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content-type = %q", ct)
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got, _ = m["text"].(string)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := &Notifier{URL: srv.URL, Client: srv.Client()}
	if err := n.Send(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if got != "hello" {
		t.Fatalf("got %q", got)
	}
}

func TestSendReportsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	n := &Notifier{URL: srv.URL, Client: srv.Client()}
	if err := n.Send(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
}

func TestFormatRun(t *testing.T) {
	s := FormatRun("下单链路", "fail", "未达标：p95 实际 900.00ms", "http://h/r/1")
	if !strings.Contains(s, "❌") || !strings.Contains(s, "p95") || !strings.Contains(s, "http://h/r/1") {
		t.Fatalf("bad format: %s", s)
	}
}
