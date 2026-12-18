package domain

import "time"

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

type Match struct {
	AlertNames []string          `yaml:"alert_names"`
	Labels     map[string]string `yaml:"labels"`
	Expression bool              `yaml:"expression"`
}

type Rule struct {
	ID       string `yaml:"id"`
	Name     string `yaml:"name"`
	Severity string `yaml:"severity"`
	Match    Match  `yaml:"match"`
	Scope    struct {
		Resource string `yaml:"resource"`
	} `yaml:"scope"`
	Checks []CheckSpec `yaml:"checks"`
}

type Profile struct {
	Name          string   `yaml:"name"`
	LabelSelector string   `yaml:"label_selector"`
	Rules         []string `yaml:"rules"`
}

type Container struct {
	Pod  string `json:"pod"`
	Name string `json:"name"`
}

type Workload struct {
	Cluster    string            `json:"cluster"`
	Namespace  string            `json:"namespace"`
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	UID        string            `json:"uid"`
	Labels     map[string]string `json:"labels,omitempty"`
	Replicas   int32             `json:"replicas"`
	Containers []Container       `json:"containers"`
}

type Alert struct {
	ID             string
	Group          string
	Name           string
	Query          string
	Labels         map[string]string
	DatasourceType string
	Health         string
	LastError      string
	LastEvaluation time.Time
	Interval       time.Duration
}

type Check struct {
	Type   CheckType `json:"type"`
	Status Status    `json:"status"`
	Reason string    `json:"reason"`
}

type Candidate struct {
	Alert       string          `json:"alert"`
	Group       string          `json:"group"`
	ID          string          `json:"id"`
	Expression  string          `json:"expression,omitempty"`
	MatchMethod string          `json:"match_method,omitempty"`
	Checks      []Check         `json:"checks"`
	Targets     []TargetFinding `json:"targets,omitempty"`
}

type TargetFinding struct {
	Container
	Scope Status `json:"scope"`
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
	Workload  Workload   `json:"workload"`
	Profile   string     `json:"profile"`
	Scenarios []Scenario `json:"scenarios"`
	Coverage  Coverage   `json:"coverage"`
}
