package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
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
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%s: invalid response: %w", path, err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("%s: unexpected data after JSON response", path)
	}
	return nil
}

func (h HTTP) Inventory(ctx context.Context) (domain.Inventory, error) {
	var inventory domain.Inventory
	var response struct {
		Status      string
		IsPartial   bool
		Warnings    []string
		Page        int
		TotalPages  int  `json:"total_pages"`
		TotalGroups *int `json:"total_groups"`
		TotalRules  *int `json:"total_rules"`
		Data        struct {
			GroupNextToken string
			Groups         []struct {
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
	if err := h.get(ctx, "/api/v1/rules", url.Values{"exclude_alerts": {"true"}}, &response); err != nil {
		return inventory, err
	}
	if response.Status != "success" {
		return inventory, fmt.Errorf("vmalert API status %q", response.Status)
	}
	// No pagination was requested. Reject responses truncated by a proxy
	// rather than turning an incomplete inventory into missing-alert tasks.
	if response.IsPartial || len(response.Warnings) > 0 || response.Data.Groups == nil ||
		response.Page > 1 || response.TotalPages > 1 || response.Data.GroupNextToken != "" ||
		(response.TotalGroups != nil && *response.TotalGroups != len(response.Data.Groups)) {
		return domain.Inventory{}, fmt.Errorf("incomplete vmalert inventory: expected all groups in one response")
	}
	for _, group := range response.Data.Groups {
		if strings.TrimSpace(group.Name) == "" || group.Rules == nil {
			return domain.Inventory{}, fmt.Errorf("incomplete vmalert group %q: expected name and rules", group.Name)
		}
		for _, rule := range group.Rules {
			if strings.TrimSpace(rule.Name) == "" || strings.TrimSpace(rule.Query) == "" {
				return domain.Inventory{}, fmt.Errorf("incomplete vmalert rule in group %q: expected name and query", group.Name)
			}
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
			default:
				return domain.Inventory{}, fmt.Errorf("unexpected vmalert rule type %q in group %q", rule.Type, group.Name)
			}
		}
	}
	if response.TotalRules != nil && *response.TotalRules != len(inventory.Recordings)+len(inventory.Alerts) {
		return domain.Inventory{}, fmt.Errorf("incomplete vmalert inventory: rule count mismatch")
	}
	return inventory, nil
}

// QueryLabels only uses current metric series to resolve selector labels.
func (h HTTP) QueryLabels(ctx context.Context, query string, now time.Time) ([]map[string]string, error) {
	var response struct {
		Status    string
		IsPartial bool `json:"isPartial"`
		Warnings  []string
		Data      struct {
			ResultType string
			Result     []struct {
				Metric map[string]string
				Value  []any
			}
		}
	}
	params := url.Values{"query": {query}, "time": {now.Format(time.RFC3339Nano)}}
	if err := h.get(ctx, "/api/v1/query", params, &response); err != nil {
		return nil, err
	}
	if response.Status != "success" || response.IsPartial || len(response.Warnings) > 0 || response.Data.ResultType != "vector" || response.Data.Result == nil {
		return nil, fmt.Errorf("VictoriaMetrics query did not return a complete vector")
	}
	var labels []map[string]string
	for _, sample := range response.Data.Result {
		if sample.Metric == nil || len(sample.Value) != 2 {
			return nil, fmt.Errorf("incomplete VictoriaMetrics sample")
		}
		_, hasTimestamp := sample.Value[0].(float64)
		raw, _ := sample.Value[1].(string)
		value, err := strconv.ParseFloat(raw, 64)
		if !hasTimestamp || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid VictoriaMetrics sample")
		}
		labels = append(labels, sample.Metric)
	}
	return labels, nil
}

type QueryStats struct {
	Requests, CacheHits, Errors int64
}

type queryKey struct {
	expr string
	at   time.Time
}

type queryResult struct {
	ready chan struct{}
	rows  []map[string]string
	err   error
}

// QueryCache belongs to one audit and datasource. Callers share immutable
// label sets and a common audit context. Failed queries may be retried.
type QueryCache struct {
	source  HTTP
	mu      sync.Mutex
	entries map[queryKey]*queryResult
	stats   QueryStats
}

func NewQueryCache(source HTTP) *QueryCache {
	return &QueryCache{source: source, entries: make(map[queryKey]*queryResult)}
}

func (c *QueryCache) Stats() QueryStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

func (c *QueryCache) QueryLabels(ctx context.Context, query string, now time.Time) ([]map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := queryKey{query, now.UTC()}
	c.mu.Lock()
	if result := c.entries[key]; result != nil {
		c.stats.CacheHits++
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-result.ready:
			return result.rows, result.err
		}
	}
	result := &queryResult{ready: make(chan struct{})}
	c.entries[key] = result
	c.stats.Requests++
	c.mu.Unlock()

	result.rows, result.err = c.source.QueryLabels(ctx, query, now)
	c.mu.Lock()
	if result.err != nil {
		c.stats.Errors++
		delete(c.entries, key)
	}
	close(result.ready)
	c.mu.Unlock()
	return result.rows, result.err
}
