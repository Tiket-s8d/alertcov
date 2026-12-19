package main

import (
	"fmt"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
	"alertcov/internal/engine"
)

// A file audit never falls through to a Kubernetes or production VM client.
func offlineTarget(namespace, cluster, path string) (domain.Workload, *engine.Fixture, error) {
	f := struct {
		Pod            string `yaml:"pod"`
		Container      string `yaml:"container"`
		Init           string `yaml:"init_container"`
		engine.Fixture `yaml:",inline"`
	}{Pod: "worker-1", Container: "app", Init: "init"}
	if path != "" {
		if err := catalog.DecodeFile(path, &f); err != nil {
			return domain.Workload{}, nil, err
		}
	}
	if namespace == "" {
		namespace = "test"
	}
	if f.Pod == "" || f.Container == "" || f.Init == "" {
		return domain.Workload{}, nil, fmt.Errorf("expected nonempty pod, container and init_container in fixture")
	}
	for _, key := range []string{"__name__", "pod", "container", "namespace", "reason"} {
		if _, ok := f.Labels[key]; ok {
			return domain.Workload{}, nil, fmt.Errorf("reserved source label %q in fixture", key)
		}
	}
	return domain.Workload{Cluster: cluster, Kind: "Fixture", Namespace: namespace, Name: f.Pod, Replicas: 1,
		Containers:     []domain.Container{{Pod: f.Pod, Name: f.Container}},
		InitContainers: []domain.Container{{Pod: f.Pod, Name: f.Init, Init: true}},
	}, &f.Fixture, nil
}
