package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetailsPodAndNode(t *testing.T) {
	var denyNodes atomic.Bool
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" {
			t.Errorf("unexpected method %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/apis/apps/v1/namespaces/prod/deployments":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[{"metadata":{"name":"api","namespace":"prod","uid":"d"}}]}`)
		case "/apis/apps/v1/namespaces/prod/replicasets":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[{"metadata":{"uid":"r","ownerReferences":[{"kind":"Deployment","uid":"d","controller":true}]}}]}`)
		case "/api/v1/namespaces/prod/pods":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[
				{"metadata":{"name":"api-a","labels":{"owner":"team","example.io/team-name":"pay","other":"hidden-pod-label"},"ownerReferences":[{"kind":"ReplicaSet","uid":"r","controller":true}]},"spec":{"nodeName":"worker-a","containers":[{"name":"app"}]},"status":{"hostIP":"10.0.0.1"}},
				{"metadata":{"name":"api-b","labels":{"owner":"other","example.io/team-name":"shop"},"ownerReferences":[{"kind":"ReplicaSet","uid":"r","controller":true}]},"spec":{"nodeName":"worker-b","containers":[{"name":"app"}]},"status":{"hostIP":"10.0.0.2"}}
			]}`)
		case "/api/v1/nodes":
			calls.Add(1)
			if denyNodes.Load() {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"forbidden","reason":"Forbidden","code":403}`)
				return
			}
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"NodeList","items":[
				{"metadata":{"name":"worker-b","labels":{"secret":"hidden-node-label"}}},
				{"metadata":{"name":"worker-a","labels":{"owner":"unrelated-node-owner"}}}
			]}`)
		case "/api/v1/rules":
			pod := `kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"} > 0 and on(namespace,pod) kube_pod_labels{label_example_io_team_name=~"pay|bank"} == 1`
			node := `increase(container_oom_events_total{container!="",container!="POD"}[5m]) > 0 and on(instance) node_labels{owner="team"}`
			now := time.Now().UTC().Format(time.RFC3339Nano)
			fmt.Fprintf(w, `{"status":"success","data":{"groups":[{"name":"team","interval":60,"rules":[
				{"type":"alerting","name":"PodTeam","query":%q,"health":"ok","lastEvaluation":%q},
				{"type":"alerting","name":"NodeTeam","query":%q,"health":"ok","lastEvaluation":%q}
			]}]}}`, pod, now, node, now)
		case "/api/v1/query":
			var metrics []string
			switch q := req.URL.Query().Get("query"); q {
			case `container_oom_events_total{namespace="prod"}`:
				metrics = []string{`{"__name__":"container_oom_events_total","namespace":"prod","pod":"api-a","container":"app","instance":"10.0.0.1:10250"}`, `{"__name__":"container_oom_events_total","namespace":"prod","pod":"api-b","container":"app","instance":"10.0.0.2:10250"}`}
			case `node_labels{instance="10.0.0.1:10250"}`:
				metrics = []string{`{"__name__":"node_labels","instance":"10.0.0.1:10250","owner":"team"}`}
			case `node_labels{instance="10.0.0.2:10250"}`:
				metrics = []string{`{"__name__":"node_labels","instance":"10.0.0.2:10250","owner":"other"}`}
			case `kube_pod_labels{pod=~"api-a|api-b",namespace="prod"} == 1`:
				metrics = []string{`{"__name__":"kube_pod_labels","namespace":"prod","pod":"api-a","label_example_io_team_name":"pay"}`, `{"__name__":"kube_pod_labels","namespace":"prod","pod":"api-b","label_example_io_team_name":"shop"}`}
			default:
				t.Errorf("unexpected query: %s", q)
			}
			for i, m := range metrics {
				metrics[i] = `{"value":[1,"1"],"metric":` + m + "}"
			}
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(metrics, ","))
		default:
			t.Errorf("unexpected path: %s", req.URL.Path)
		}
	}))
	defer api.Close()
	args := []string{"audit", "--kubeconfig", testKubeconfig(t, api.URL), "--namespace", "prod", "--vmalert", api.URL, "--vm", api.URL, "--rules", "../../rules", "--profile", "../../profiles/kubernetes-full.yaml", "--details"}
	var out, stderr bytes.Buffer
	if err := run(t.Context(), args, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"PASS api-a/app node=worker-a", "FAIL api-b/app node=worker-b",
		`PASS node_labels{owner="team"} — actual="team", Kubernetes Pod owner="team"`,
		`FAIL node_labels{owner="team"} — actual="other", Kubernetes Pod owner="other"`,
		`FAIL kube_pod_labels{label_example_io_team_name=~"pay|bank"} — actual="shop", Kubernetes Pod example.io/team-name="shop"`,
		`instance="10.0.0.2:10250", Pod hostIP="10.0.0.2"`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %s", want, out.String())
		}
	}
	if calls.Load() != 1 || strings.Contains(out.String(), "hidden-") {
		t.Fatal("unexpected Node reads or unrelated labels in output")
	}
	denyNodes.Store(true)
	out.Reset()
	stderr.Reset()
	if err := run(t.Context(), args, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "list nodes") || !strings.Contains(out.String(), `FAIL node_labels{owner="team"} — actual="other", Kubernetes Pod owner="other"`) || strings.Contains(out.String(), "Kubernetes Node owner") {
		t.Fatalf("unexpected fallback: %s %s", stderr.String(), out.String())
	}
}
