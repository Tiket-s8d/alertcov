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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func testKubeconfig(t *testing.T, url string) string {
	t.Helper()
	kubeconfig := filepath.Join(t.TempDir(), "config")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fake\n  cluster:\n    server: %s\ncontexts:\n- name: fake\n  context:\n    cluster: fake\n    user: fake\ncurrent-context: fake\nusers:\n- name: fake\n  user: {}\n", url)
	if err := os.WriteFile(kubeconfig, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	return kubeconfig
}

func TestAuditEndToEnd(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var metricsQueried atomic.Bool
	var podLabelsQueried atomic.Bool
	var emptyInventory atomic.Bool
	var multiple atomic.Bool
	var selectorQueried atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "expected read-only request", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/production/deployments":
			if multiple.Load() {
				fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[{"metadata":{"name":"zz","namespace":"production","uid":"dep2"}},{"metadata":{"name":"payment","namespace":"production","uid":"dep1"}}]}`)
				return
			}
			switch r.URL.Query().Get("labelSelector") {
			case "":
			case "team=payments":
				selectorQueried.Store(true)
			default:
				http.Error(w, "unexpected label selector", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[{"metadata":{"name":"payment","namespace":"production","uid":"dep1"},"spec":{"replicas":1}}]}`)
		case "/apis/apps/v1/namespaces/production/replicasets":
			if multiple.Load() {
				fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[{"metadata":{"uid":"rs1","ownerReferences":[{"kind":"Deployment","uid":"dep1","controller":true}]}},{"metadata":{"uid":"rs2","ownerReferences":[{"kind":"Deployment","uid":"dep2","controller":true}]}}]}`)
				return
			}
			if r.URL.Query().Get("labelSelector") != "" {
				http.Error(w, "ReplicaSet must be resolved by ownership", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[{"metadata":{"uid":"rs1","ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"payment","uid":"dep1","controller":true}]}}]}`)
		case "/api/v1/namespaces/production/pods":
			if multiple.Load() {
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[
					{"metadata":{"name":"payment-123","ownerReferences":[{"kind":"ReplicaSet","uid":"rs1","controller":true}]},"spec":{"containers":[{"name":"app"}],"initContainers":[{"name":"init"}]}},
					{"metadata":{"name":"zz-123","ownerReferences":[{"kind":"ReplicaSet","uid":"rs2","controller":true}]},"spec":{"containers":[{"name":"app"}]}},
					{"metadata":{"name":"old","ownerReferences":[{"kind":"ReplicaSet","uid":"rs1","controller":true}]},"status":{"phase":"Failed"}},
					{"metadata":{"name":"deleting","deletionTimestamp":"2026-01-01T00:00:00Z","ownerReferences":[{"kind":"ReplicaSet","uid":"rs1","controller":true}]}}
				]}`)
				return
			}
			if r.URL.Query().Get("labelSelector") != "" {
				http.Error(w, "Pod must be resolved by ownership", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"name":"payment-123","namespace":"production","ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"payment-rs","uid":"rs1","controller":true}]},"spec":{"containers":[{"name":"app"},{"name":"sidecar"}]},"status":{"phase":"Running"}}]}`)
		case "/api/v1/rules":
			if emptyInventory.Load() {
				fmt.Fprint(w, `{"status":"success","data":{"groups":[]}}`)
				return
			}
			recording := `max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff",team="payments"}[5m])`
			query := `pod:crashloop:max >= 1 and on(namespace,pod) kube_pod_labels{label_kth_pro_devops_team="payments"} == 1`
			fmt.Fprintf(w, `{"status":"success","data":{"groups":[{"name":"kubernetes","interval":60,"rules":[{"id":"2","type":"recording","name":"pod:crashloop:max","query":%q,"health":"ok","lastEvaluation":%q,"datasourceType":"prometheus"},{"id":"1","type":"alerting","name":"ContainerRestartProblem","query":%q,"health":"ok","lastEvaluation":%q,"datasourceType":"prometheus"}]}]}}`, recording, now, query, now)
		case "/api/v1/query":
			if strings.HasPrefix(r.URL.Query().Get("query"), "kube_pod_labels{") {
				podLabelsQueried.Store(true)
				fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"value":[1700000000,"1"],"metric":{"__name__":"kube_pod_labels","namespace":"production","pod":"payment-123","label_kth_pro_devops_team":"payments"}}]}}`)
				return
			}
			metricsQueried.Store(true)
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"value":[1700000000,"1"],"metric":{"__name__":"kube_pod_container_status_waiting_reason","namespace":"production","pod":"payment-123","container":"app","reason":"CrashLoopBackOff","team":"payments"}},{"value":[1700000000,"1"],"metric":{"__name__":"kube_pod_container_status_waiting_reason","namespace":"production","pod":"payment-123","container":"sidecar","reason":"CrashLoopBackOff","team":"payments"}}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	kubeconfig := testKubeconfig(t, server.URL)
	var stdout, stderr bytes.Buffer
	args := []string{"audit", "--kubeconfig", kubeconfig, "--namespace", "production", "--vmalert", server.URL, "--vm", server.URL, "--format", "json", "--rules", "../../rules", "--profile", "../../profiles/kubernetes-deployment.yaml"}
	if err := run(context.Background(), args, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var reports []domain.Report
	if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Coverage.Percent == nil || *reports[0].Coverage.Percent != 100 || !metricsQueried.Load() || !podLabelsQueried.Load() {
		t.Fatalf("expected complete coverage with VM lookup: %s", stdout.String())
	}
	if reports[0].Scenarios[0].Candidates[0].MatchMethod != "recording_rule" {
		t.Fatalf("expected recording rule match: %s", stdout.String())
	}
	if selectorQueried.Load() {
		t.Fatal("default profile should not select labels")
	}
	if tool := os.Getenv("VMALERT_TOOL"); tool != "" {
		t.Run("full mode with real evaluator and read-only fake cluster", func(t *testing.T) {
			var out, logs bytes.Buffer
			flags := append(slices.Clone(args), "--mode", "full", "--vmalert-tool", tool)
			if err := run(t.Context(), flags, &out, &logs); err != nil {
				t.Fatal(err)
			}
			var got []domain.Report
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || got[0].Mode != "static" || got[1].Mode != "behavioral" || got[0].Coverage.Pass != 1 || got[1].Coverage.Pass != 1 {
				t.Fatalf("full: %s %s", out.String(), logs.String())
			}
		})
	}
	multiple.Store(true)
	fullArgs := append([]string{}, args[:len(args)-1]...)
	fullArgs = append(fullArgs, "../../profiles/kubernetes-full.yaml", "--stats", "--workers", "2")
	stdout.Reset()
	if err := run(context.Background(), fullArgs, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var fullReports []domain.Report
	if err := json.Unmarshal(stdout.Bytes(), &fullReports); err != nil {
		t.Fatal(err)
	}
	if len(fullReports) != 2 || fullReports[0].Workload.Name != "payment" || len(fullReports[0].Scenarios) != 11 ||
		len(fullReports[0].Workload.FailedPods) != 1 || len(fullReports[0].Workload.DeletingPods) != 1 ||
		fullReports[0].Coverage.Skipped != 0 || fullReports[1].Coverage.Skipped != 1 ||
		!strings.Contains(stderr.String(), "vm_requests=4 vm_errors=0") {
		t.Fatalf("unexpected full results: %s %s", stderr.String(), stdout.String())
	}
	multiple.Store(false)
	oomServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v1/rules":
			expr := `increase(container_oom_events_total{container!="", container!="POD"}[5m]) > 0 and on (instance) node_labels{owner="test-team"}`
			fmt.Fprintf(w, `{"status":"success","data":{"groups":[{"name":"nodes","interval":60,"rules":[{"type":"alerting","name":"NodeOOM","query":%q,"health":"ok","lastEvaluation":%q,"datasourceType":"prometheus"}]}]}}`, expr, now)
		case "/api/v1/query":
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer oomServer.Close()
	oomArgs := []string{"audit", "--kubeconfig", kubeconfig, "--namespace", "production", "--vmalert", oomServer.URL, "--vm", oomServer.URL, "--rules", "../../rules", "--profile", "../../profiles/kubernetes-full.yaml", "--details"}
	stdout.Reset()
	stderr.Reset()
	if err := run(t.Context(), oomArgs, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "UNKNOWN kubernetes.oomkilled") || !strings.Contains(stdout.String(), "NodeOOM (nodes)") || !strings.Contains(stdout.String(), "PASS alert_exists: loaded alert matched by expression") || strings.Contains(stderr.String(), "kubernetes.oomkilled: no match") {
		t.Fatalf("expected OOM detection before VM evidence: %s %s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "kubernetes.crashloop: no match in vmalert /api/v1/rules (alerts=1 recordings=0)") {
		t.Fatalf("missing inventory diagnostics: %s", stderr.String())
	}
	t.Run("coverage label independence", func(t *testing.T) {
		testCoverageLabels(t, kubeconfig, now)
	})
	profile := filepath.Join(t.TempDir(), "profile.yaml")
	if err := os.WriteFile(profile, []byte("name: payments\nlabel_selector: 'team=payments'\nrules: [kubernetes.crashloop]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args[len(args)-1] = profile
	stdout.Reset()
	if err := run(context.Background(), args, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
		t.Fatal(err)
	}
	if !selectorQueried.Load() || len(reports) != 1 || len(reports[0].Workload.Containers) != 2 || reports[0].Coverage.Percent == nil || *reports[0].Coverage.Percent != 100 {
		t.Fatalf("expected label-filtered deployment and its unlabeled containers: %s", stdout.String())
	}
	taskFile := filepath.Join(t.TempDir(), "tasks.md")
	emptyInventory.Store(true)
	stdout.Reset()
	if err := run(context.Background(), append(args, "--handoff", taskFile), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(taskFile)
	if err != nil || !json.Valid(stdout.Bytes()) || !strings.Contains(string(doc), "FAIL · production/payment") || !strings.Contains(string(doc), "CrashLoopBackOff") || !strings.Contains(string(doc), "payment-123") {
		t.Fatalf("handoff %v: %s", err, doc)
	}
	if err := os.WriteFile(profile, []byte("name: invalid\nlabel_selector: 'team in ('\nrules: [kubernetes.crashloop]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"validate", "--rules", "../../rules", "--profile", profile}, &stdout, &stderr); err == nil {
		t.Fatal("expected validation error for malformed label_selector")
	}
}

func testCoverageLabels(t *testing.T, kubeconfig, now string) {
	// Only the output labels vary across these audits. Even the misleading
	// alert with the built-in CrashLoop name must never enter the report.
	var baseline string
	for _, labels := range []string{`{}`, `{"coverage_rule":"kubernetes.oomkilled"}`, `{"coverage_rule":"kubernetes.crashloop"}`} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/api/v1/rules":
				query := `increase(container_oom_events_total{container!="",container!="POD"}[5m]) > 0 and on(instance) node_labels{owner="team"}`
				fmt.Fprintf(w, `{"status":"success","data":{"groups":[{"name":"team","interval":60,"rules":[
					{"type":"alerting","name":"Custom","query":%q,"labels":%s,"health":"ok","lastEvaluation":%q},
					{"type":"alerting","name":"KubePodCrashLooping","query":"up == 0","labels":%s,"health":"ok","lastEvaluation":%q}
				]}]}}`, query, labels, now, labels, now)
			case "/api/v1/query":
				switch req.URL.Query().Get("query") {
				case `container_oom_events_total{namespace="production"}`:
					fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[
						{"value":[1,"0"],"metric":{"__name__":"container_oom_events_total","namespace":"production","pod":"payment-123","container":"app","instance":"n1"}},
						{"value":[1,"0"],"metric":{"__name__":"container_oom_events_total","namespace":"production","pod":"payment-123","container":"sidecar","instance":"n1"}}
					]}}`)
				case `node_labels{instance="n1"}`:
					fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"1"],"metric":{"__name__":"node_labels","instance":"n1","owner":"team"}}]}}`)
				default:
					t.Errorf("unexpected query: %s", req.URL.Query().Get("query"))
				}
			default:
				http.NotFound(w, req)
			}
		}))
		args := []string{"audit", "--kubeconfig", kubeconfig, "--namespace", "production", "--vmalert", api.URL, "--vm", api.URL, "--rules", "../../rules", "--profile", "../../profiles/kubernetes-full.yaml", "--format", "json"}
		var out, stderr bytes.Buffer
		err := run(t.Context(), args, &out, &stderr)
		api.Close()
		if err != nil {
			t.Fatal(err)
		}
		if baseline != "" && baseline != out.String() {
			t.Fatalf("output changed with labels %s: %s", labels, out.String())
		}
		baseline = out.String()
		var reports []domain.Report
		if err := json.Unmarshal(out.Bytes(), &reports); err != nil {
			t.Fatal(err)
		}
		if len(reports) != 1 || reports[0].Coverage.Pass != 1 || reports[0].Coverage.Unknown != 0 {
			t.Fatalf("expected only OOM to pass: %s", baseline)
		}
		for _, s := range reports[0].Scenarios {
			if s.RuleID == "kubernetes.oomkilled" && (s.Status != domain.Pass || s.Candidates[0].MatchMethod != "expression") {
				t.Fatalf("OOM was not matched by query: %+v", s)
			}
			if s.RuleID == "kubernetes.crashloop" && (s.Status != domain.Fail || s.Candidates[0].Checks[0].Status != domain.Fail) {
				t.Fatalf("metadata changed CrashLoop result: %+v", s)
			}
		}
	}
}
