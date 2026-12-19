package provider

import (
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

func TestInventoryDurations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"groups":[{"name":"g","interval":30,"rules":[{"name":"a","type":"alerting","query":"up","duration":90.5,"keep_firing_for":120}]}]}}`)
	}))
	defer server.Close()
	inv, err := (HTTP{Base: server.URL}).Inventory(t.Context())
	if err != nil || len(inv.Alerts) != 1 {
		t.Fatalf("%+v %v", inv, err)
	}
	a := inv.Alerts[0]
	if a.For != 90500*time.Millisecond || a.KeepFiringFor != 2*time.Minute || a.Interval != 30*time.Second {
		t.Fatalf("unexpected durations: %+v", a)
	}
}

func TestQueryLabelsAlwaysReadsFreshData(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/tenant/api/v1/query" || q.Get("time") == "" || q.Get("nocache") != "1" || q.Get("query") != "up" {
			t.Error("unexpected VM request")
		}
		n := calls.Add(1)
		if n == 1 {
			http.Error(w, "unavailable", 503)
			return
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"pod":"p%d"},"value":[1,"1"]}]}}`, n)
	}))
	defer server.Close()
	stats := &QueryStats{}
	vm := HTTP{Base: server.URL + "/tenant/", Stats: stats}
	now := time.Now()
	if _, err := vm.QueryLabels(t.Context(), "up", now); err == nil {
		t.Fatal("expected HTTP error")
	}
	for _, want := range []string{"p2", "p3"} {
		rows, err := vm.QueryLabels(t.Context(), "up", now)
		if err != nil || len(rows) != 1 || rows[0]["pod"] != want {
			t.Fatalf("expected %s, got %v, %v", want, rows, err)
		}
	}
	if stats.Requests.Load() != 3 || stats.Errors.Load() != 1 || calls.Load() != 3 {
		t.Fatalf("requests %d, errors %d, calls %d", stats.Requests.Load(), stats.Errors.Load(), calls.Load())
	}
}
