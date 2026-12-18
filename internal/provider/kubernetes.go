package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"alertcov/internal/domain"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/typed/apps/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"
)

func Workloads(ctx context.Context, kubeconfig, namespace, cluster, labelSelector string) ([]domain.Workload, error) {
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	loading.ExplicitPath = kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	apps, err := v1.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	c, err := core.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	deployments, err := apps.Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, fmt.Errorf("deployments: %w", err)
	}
	sets, err := apps.ReplicaSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("replicasets: %w", err)
	}
	pods, err := c.Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("pods: %w", err)
	}
	owners := map[types.UID]types.UID{}
	for i := range sets.Items {
		rs := &sets.Items[i]
		if owner := metav1.GetControllerOf(rs); owner != nil && owner.Kind == "Deployment" {
			owners[rs.UID] = owner.UID
		}
	}
	result := make([]domain.Workload, 0, len(deployments.Items))
	index := map[types.UID]int{}
	for _, d := range deployments.Items {
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		index[d.UID] = len(result)
		result = append(result, domain.Workload{
			Cluster: cluster, Namespace: d.Namespace, Kind: "Deployment", Name: d.Name,
			UID: string(d.UID), Labels: d.Labels, Replicas: replicas,
			Containers: []domain.Container{},
		})
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "ReplicaSet" {
			continue
		}
		deployment, ok := index[owners[owner.UID]]
		if !ok {
			continue
		}
		w := &result[deployment]
		if pod.DeletionTimestamp != nil {
			w.DeletingPods = append(w.DeletingPods, pod.Name)
		}
		if pod.Status.Phase == "Failed" {
			w.FailedPods = append(w.FailedPods, pod.Name)
		}
		if pod.DeletionTimestamp != nil || pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded" {
			continue
		}
		for _, container := range pod.Spec.InitContainers {
			w.InitContainers = append(w.InitContainers, domain.Container{Pod: pod.Name, Name: container.Name, Init: true})
		}
		for _, container := range pod.Spec.Containers {
			result[deployment].Containers = append(result[deployment].Containers, domain.Container{Pod: pod.Name, Name: container.Name})
		}
	}
	for i := range result {
		slices.Sort(result[i].FailedPods)
		slices.Sort(result[i].DeletingPods)
		for _, targets := range [][]domain.Container{result[i].Containers, result[i].InitContainers} {
			sort.Slice(targets, func(a, b int) bool {
				x, y := targets[a], targets[b]
				if x.Pod != y.Pod {
					return x.Pod < y.Pod
				}
				return x.Name < y.Name
			})
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Namespace != result[j].Namespace {
			return result[i].Namespace < result[j].Namespace
		}
		return result[i].Name < result[j].Name
	})
	return result, nil
}
