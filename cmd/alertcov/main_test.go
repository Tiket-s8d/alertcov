package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestAuditEndToEnd(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var metricsQueried atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/production/deployments":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[{"metadata":{"name":"payment","namespace":"production","uid":"dep1"},"spec":{"replicas":1}}]}`)
		case "/apis/apps/v1/namespaces/production/replicasets":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[{"metadata":{"uid":"rs1","ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"payment","uid":"dep1","controller":true}]}}]}`)
		case "/api/v1/namespaces/production/pods":
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"payment-123","namespace":"production","ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"payment-rs","uid":"rs1","controller":true}]},"spec":{"containers":[{"name":"app"},{"name":"sidecar"}]},"status":{"phase":"Running"}}]}`)
		case "/api/v1/rules":
			query := `max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff",team="payments"}[5m]) >= 1`
			fmt.Fprintf(w, `{"status":"success","data":{"groups":[{"name":"kubernetes","interval":60,"rules":[{"id":"1","type":"alerting","name":"KubePodCrashLooping","query":%q,"health":"ok","lastEvaluation":%q,"datasourceType":"prometheus"}]}]}}`, query, now)
		case "/api/v1/query":
			metricsQueried.Store(true)
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"kube_pod_container_status_waiting_reason","namespace":"production","pod":"payment-123","container":"app","reason":"CrashLoopBackOff","team":"payments"}},{"metric":{"__name__":"kube_pod_container_status_waiting_reason","namespace":"production","pod":"payment-123","container":"sidecar","reason":"CrashLoopBackOff","team":"payments"}}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	kubeconfig := filepath.Join(t.TempDir(), "config")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fake\n  cluster:\n    server: %s\ncontexts:\n- name: fake\n  context:\n    cluster: fake\n    user: fake\ncurrent-context: fake\nusers:\n- name: fake\n  user: {}\n", server.URL)
	if err := os.WriteFile(kubeconfig, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"audit", "--kubeconfig", kubeconfig, "--namespace", "production", "--vmalert", server.URL, "--vm", server.URL, "--format", "json", "--rules", "../../rules", "--profile", "../../profiles/kubernetes-deployment.yaml"}
	if err := run(context.Background(), args, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var reports []domain.Report
	if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Coverage.Percent == nil || *reports[0].Coverage.Percent != 100 || !metricsQueried.Load() {
		t.Fatalf("expected complete coverage with VM lookup: %s", stdout.String())
	}
}
