package domain

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

type Status string

const (
	Pass    Status = "PASS"
	Fail    Status = "FAIL"
	Unknown Status = "UNKNOWN"
	Skipped Status = "SKIPPED"
)

type CheckType string

const (
	Exists CheckType = "alert_exists"
	Scope  CheckType = "alert_scope"
	Health CheckType = "alert_health"
)

type CheckSpec struct {
	Type CheckType `yaml:"type"`
}

func (c *CheckSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return node.Decode(&c.Type)
	}
	if node.Kind != yaml.MappingNode || len(node.Content) != 2 || node.Content[0].Value != "type" {
		return fmt.Errorf("line %d: expected a check name or {type: name}", node.Line)
	}
	return node.Content[1].Decode(&c.Type)
}

// Match is accepted for compatibility with existing YAML. The matcher
// always evaluates the semantic definition, including legacy CrashLoop.
type Match struct {
	AlertNames []string          `yaml:"alert_names"`
	Labels     map[string]string `yaml:"labels"`
	Expression bool              `yaml:"expression"`
}

type Condition struct {
	Operator string  `yaml:"operator"`
	Value    float64 `yaml:"value"`
}

type SemanticSpec struct {
	Behavior      *BehaviorSpec         `yaml:"-" json:"behavior,omitempty"`
	MinWindow     string                `yaml:"-" json:"min_window,omitempty"`
	HealthyLabels map[string]string     `yaml:"-" json:"healthy_labels,omitempty"`
	Requires      *TimestampRequirement `yaml:"-" json:"requires,omitempty"`
	Mode          string                `yaml:"mode"`
	Window        string                `yaml:"window"`
	Alternatives  []string              `yaml:"reasons"`
	Metric        string                `yaml:"metric"`
	Labels        map[string]string     `yaml:"labels"`
	Condition     Condition             `yaml:"condition"`
}

type BehaviorSpec struct {
	Within   string  `yaml:"within" json:"within,omitempty"`
	Kind     string  `yaml:"kind" json:"kind"`
	Healthy  float64 `yaml:"healthy" json:"healthy"`
	Failure  float64 `yaml:"failure" json:"failure"`
	Recovery string  `yaml:"recovery" json:"recovery"`
}

type TimestampRequirement struct {
	AlternativeCounter string   `yaml:"alternative_counter,omitempty" json:"alternative_counter,omitempty"`
	Metric             string   `yaml:"metric" json:"metric"`
	MaxAge             string   `yaml:"max_age" json:"max_age"`
	On                 []string `yaml:"on" json:"on"`
}

func (s SemanticSpec) WindowDescription() string {
	if s.MinWindow != "" && s.MinWindow != s.Window {
		return s.MinWindow + ".." + s.Window
	}
	return s.Window
}

type Rule struct {
	ID       string         `yaml:"id"`
	Name     string         `yaml:"name"`
	Severity string         `yaml:"severity"`
	Match    Match          `yaml:"match"`
	Semantic *SemanticSpec  `yaml:"semantic"`
	Variants []SemanticSpec `yaml:"semantic_alternatives"`
	Scope    struct {
		Resource string `yaml:"resource"`
		Include  string `yaml:"include"`
	} `yaml:"scope"`
	Checks []CheckSpec `yaml:"checks"`
}

// SemanticDefinition keeps existing crashloop profiles compatible.
func (r Rule) SemanticDefinition() SemanticSpec {
	if r.Semantic != nil {
		return *r.Semantic
	}
	return SemanticSpec{
		Metric:    "kube_pod_container_status_waiting_reason",
		Labels:    map[string]string{"reason": "CrashLoopBackOff"},
		Condition: Condition{Operator: ">", Value: 0},
	}
}

func (r Rule) SemanticDefinitions() []SemanticSpec {
	return append([]SemanticSpec{r.SemanticDefinition()}, r.Variants...)
}

func (c Condition) Matches(value float64) bool {
	switch c.Operator {
	case ">":
		return value > c.Value
	case ">=":
		return value >= c.Value
	case "==":
		return value == c.Value
	case "!=":
		return value != c.Value
	case "<":
		return value < c.Value
	case "<=":
		return value <= c.Value
	default:
		return false
	}
}

type Profile struct {
	LabelMappings []LabelMapping `yaml:"label_mappings"`
	Name          string         `yaml:"name"`
	LabelSelector string         `yaml:"label_selector"`
	Rules         []string       `yaml:"rules"`
}

type Container struct {
	Init   bool   `json:"init,omitempty"`
	Reason string `json:"reason,omitempty"`
	Pod    string `json:"pod"`
	Name   string `json:"name"`
}

// PodContext is kept inside the audit. Reports include only labels used by
// the alert, never a dump of Pod and Node metadata.
type PodContext struct {
	UID        string
	Labels     map[string]string
	NodeName   string
	HostIP     string
	NodeLabels map[string]string
}

type Workload struct {
	Pods           map[string]PodContext `json:"-"`
	InitContainers []Container           `json:"init_containers,omitempty"`
	FailedPods     []string              `json:"failed_pods,omitempty"`
	DeletingPods   []string              `json:"deleting_pods,omitempty"`
	Cluster        string                `json:"cluster"`
	Namespace      string                `json:"namespace"`
	Kind           string                `json:"kind"`
	Name           string                `json:"name"`
	UID            string                `json:"uid"`
	Labels         map[string]string     `json:"labels,omitempty"`
	Replicas       int32                 `json:"replicas"`
	Containers     []Container           `json:"containers"`
}

func (c Container) String() string {
	name := c.Pod
	if c.Name != "" {
		name += "/" + c.Name
	}
	if c.Reason != "" {
		name += " [" + c.Reason + "]"
	}
	return name
}

type Alert struct {
	For, KeepFiringFor time.Duration
	ID                 string
	Group              string
	Name               string
	Query              string
	Labels             map[string]string
	DatasourceType     string
	Health             string
	LastError          string
	LastEvaluation     time.Time
	Interval           time.Duration
}

type Inventory struct {
	Alerts     []Alert
	Recordings []Alert
}

type Check struct {
	Type   CheckType `json:"type"`
	Status Status    `json:"status"`
	Reason string    `json:"reason"`
}

type Candidate struct {
	Alert            string          `json:"alert"`
	Group            string          `json:"group"`
	ID               string          `json:"id"`
	Expression       string          `json:"expression,omitempty"`
	ResolvedSelector string          `json:"resolved_selector,omitempty"`
	MatchMethod      string          `json:"match_method,omitempty"`
	RecordingRules   []string        `json:"recording_rules,omitempty"`
	Checks           []Check         `json:"checks"`
	Targets          []TargetFinding `json:"targets,omitempty"`
}

type TargetFinding struct {
	Container
	Behavior   Status             `json:"behavior,omitempty"`
	Scope      Status             `json:"scope"`
	Node       string             `json:"node,omitempty"`
	Conditions []ConditionFinding `json:"conditions,omitempty"`
}

type ConditionFinding struct {
	Status    Status `json:"status"`
	Condition string `json:"condition"`
	Reason    string `json:"reason"`
}

type Scenario struct {
	RuleID     string      `json:"rule_id"`
	Severity   string      `json:"severity"`
	Status     Status      `json:"status"`
	Reason     string      `json:"reason"`
	Candidates []Candidate `json:"candidates"`
}

type Coverage struct {
	Pass    int      `json:"pass"`
	Fail    int      `json:"fail"`
	Unknown int      `json:"unknown"`
	Skipped int      `json:"skipped"`
	Percent *float64 `json:"percent"`
}

func Calculate(scenarios []Scenario) Coverage {
	var c Coverage
	for _, scenario := range scenarios {
		switch scenario.Status {
		case Pass:
			c.Pass++
		case Fail:
			c.Fail++
		case Skipped:
			c.Skipped++
		default:
			c.Unknown++
		}
	}
	total := c.Pass + c.Fail + c.Unknown
	if total > 0 {
		percent := 100 * float64(c.Pass) / float64(total)
		c.Percent = &percent
	}
	return c
}

type Report struct {
	Mode      string     `json:"mode,omitempty"`
	Workload  Workload   `json:"workload"`
	Profile   string     `json:"profile"`
	Scenarios []Scenario `json:"scenarios"`
	Coverage  Coverage   `json:"coverage"`
}
