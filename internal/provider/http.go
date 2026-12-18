package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"alertcov/internal/domain"
)

type HTTP struct {
	Base   string
	Token  string
	Client *http.Client
}

func (h HTTP) get(ctx context.Context, path string, params url.Values, target any) error {
	endpoint, err := url.Parse(strings.TrimRight(h.Base, "/") + path)
	if err != nil {
		return err
	}
	if endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return fmt.Errorf("endpoint must use HTTP or HTTPS")
	}
	endpoint.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return err
	}
	if h.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.Token)
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(target)
}

func (h HTTP) Inventory(ctx context.Context) (domain.Inventory, error) {
	var inventory domain.Inventory
	var response struct {
		Status string
		Data   struct {
			Groups []struct {
				Name     string
				Interval float64
				Rules    []struct {
					ID, Name, Query, Type, DatasourceType, Health, LastError string
					LastEvaluation                                           time.Time
					Labels                                                   map[string]string
				}
			}
		}
	}
	if err := h.get(ctx, "/api/v1/rules", nil, &response); err != nil {
		return inventory, err
	}
	if response.Status != "success" {
		return inventory, fmt.Errorf("vmalert API status %q", response.Status)
	}
	for _, group := range response.Data.Groups {
		for _, rule := range group.Rules {
			loaded := domain.Alert{
				ID: rule.ID, Group: group.Name, Name: rule.Name, Query: rule.Query,
				Labels: rule.Labels, DatasourceType: rule.DatasourceType,
				Health: rule.Health, LastError: rule.LastError, LastEvaluation: rule.LastEvaluation,
				Interval: time.Duration(group.Interval * float64(time.Second)),
			}
			switch rule.Type {
			case "alerting":
				inventory.Alerts = append(inventory.Alerts, loaded)
			case "recording":
				inventory.Recordings = append(inventory.Recordings, loaded)
			}
		}
	}
	return inventory, nil
}

// QueryLabels only uses current metric series to resolve selector labels.
func (h HTTP) QueryLabels(ctx context.Context, query string, now time.Time) ([]map[string]string, error) {
	var response struct {
		Status    string
		IsPartial bool `json:"isPartial"`
		Data      struct {
			ResultType string
			Result     []struct{ Metric map[string]string }
		}
	}
	params := url.Values{"query": {query}, "time": {now.Format(time.RFC3339Nano)}}
	if err := h.get(ctx, "/api/v1/query", params, &response); err != nil {
		return nil, err
	}
	if response.Status != "success" || response.IsPartial || response.Data.ResultType != "vector" {
		return nil, fmt.Errorf("VictoriaMetrics query did not return a successful vector")
	}
	var labels []map[string]string
	for _, sample := range response.Data.Result {
		labels = append(labels, sample.Metric)
	}
	return labels, nil
}
