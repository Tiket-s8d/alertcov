package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestInventoryRequiresCompleteResponse(t *testing.T) {
	const alert = `{"name":"alert","type":"alerting","query":"up == 0"}`
	const rec = `{"name":"record","type":"recording","query":"sum(up)"}`
	const groups = `[{"name":"group","rules":[` + alert + "," + rec + `]}]`
	for _, test := range []struct {
		name, body string
		valid      bool
	}{
		{"complete", `{"status":"success","total_groups":1,"total_rules":2,"data":{"groups":` + groups + `}}`, true},
		{"empty", `{"status":"success","data":{"groups":[]}}`, true},
		{"missing", `{"status":"success","data":{}}`, false},
		{"null", `{"status":"success","data":{"groups":null}}`, false},
		{"partial", `{"status":"success","isPartial":true,"data":{"groups":[]}}`, false},
		{"page", `{"status":"success","page":1,"total_pages":2,"data":{"groups":` + groups + `}}`, false},
		{"next", `{"status":"success","data":{"groupNextToken":"abc","groups":[]}}`, false},
		{"count", `{"status":"success","total_rules":3,"data":{"groups":` + groups + `}}`, false},
		{"incomplete group", `{"status":"success","data":{"groups":[{"name":"group"}]}}`, false},
		{"incomplete rule", `{"status":"success","data":{"groups":[{"name":"group","rules":[` + alert + `,{}]}]}}`, false},
		{"unknown type", `{"status":"success","data":{"groups":[{"name":"group","rules":[{"name":"a","query":"up"}]}]}}`, false},
		{"error", `{"status":"error","data":{"groups":[]}}`, false},
		{"truncated", `{"status":"success","data":`, false},
		{"trailing data", `{"status":"success","data":{"groups":[]}} {}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/v1/rules" || r.Header.Get("Authorization") != "Bearer test" || r.URL.Query().Get("exclude_alerts") != "true" {
					t.Errorf("unexpected inventory request")
				}
				fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			inv, err := (HTTP{Base: server.URL, Token: "test"}).Inventory(t.Context())
			if (err == nil) != test.valid {
				t.Fatalf("unexpected result %v: %+v", err, inv)
			}
			if test.name == "complete" {
				if len(inv.Alerts) != 1 || len(inv.Recordings) != 1 {
					t.Fatalf("incomplete inventory: %+v", inv)
				}
			} else if len(inv.Alerts)+len(inv.Recordings) != 0 {
				t.Fatalf("partial inventory escaped: %+v", inv)
			}
		})
	}
}

func TestQueryLabelsRejectsPartialOrInvalidSamples(t *testing.T) {
	for _, body := range []string{
		`{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[]}}`,
		`{"status":"success","data":{"resultType":"vector"}}`,
		`{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		`{"status":"success","data":{"resultType":"vector","result":[{}]}}`,
		`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"NaN"]}]}}`,
		`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[null,"1"]}]}}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		rows, err := (HTTP{Base: server.URL}).QueryLabels(t.Context(), "up", time.Now())
		server.Close()
		if err == nil || rows != nil {
			t.Errorf("accepted invalid response %s", body)
		}
	}
}

func TestQueryCache(t *testing.T) {
	var calls atomic.Int64
	entered, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/tenant/api/v1/query" || r.URL.Query().Get("time") == "" {
			t.Error("unexpected VM request")
		}
		switch calls.Add(1) {
		case 1:
			http.Error(w, "unavailable", 503)
			return
		case 2:
			close(entered)
			<-release
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"pod":"p"},"value":[1,"1"]}]}}`)
	}))
	defer server.Close()
	cache := NewQueryCache(HTTP{Base: server.URL + "/tenant/"})
	now := time.Now()
	if _, err := cache.QueryLabels(t.Context(), "up", now); err == nil {
		t.Fatal("expected HTTP error")
	}
	done := make(chan error, 2)
	query := func() {
		rows, err := cache.QueryLabels(t.Context(), "up", now)
		if err == nil && (len(rows) != 1 || rows[0]["pod"] != "p") {
			err = fmt.Errorf("bad result: %v", rows)
		}
		done <- err
	}
	go query()
	<-entered
	go query()
	deadline := time.Now().Add(time.Second)
	for cache.Stats().CacheHits == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []queryKey{{"up", now.UTC()}, {"up", now.Add(time.Second)}, {"down", now}} {
		if _, err := cache.QueryLabels(t.Context(), key.expr, key.at); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.QueryLabels(ctx, "up", now); err != context.Canceled {
		t.Fatal(err)
	}
	if got := cache.Stats(); got != (QueryStats{Requests: 4, CacheHits: 2, Errors: 1}) || calls.Load() != 4 {
		t.Fatalf("unexpected stats %+v, requests %d", got, calls.Load())
	}
}
