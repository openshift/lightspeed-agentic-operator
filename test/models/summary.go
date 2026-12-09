package models

import (
	"fmt"
	"strings"
)

const (
	ResultPassed = "passed"
	ResultFailed = "failed"
)

// Summary is the smoke-summary interchange format written by the smoke job
// and consumed by modelversions swap.
type Summary struct {
	GeneratedAt    string `json:"generatedAt,omitempty"`
	OperatorCommit string `json:"operatorCommit,omitempty"`
	// ModelVersions is the model-versions.yaml content the job ran against.
	ModelVersions string `json:"modelVersions,omitempty"`
	// RouteFilter lists the routes a partial local run was limited to
	// (E2E_SMOKE_ROUTES). Empty means the whole matrix ran.
	RouteFilter []string `json:"routeFilter,omitempty"`
	Results     []Run    `json:"results"`
	// Swapped holds locked rows built from unexpired history records. They are
	// kept apart from Results so that swap never takes them as a last run.
	Swapped []SwappedRow `json:"swapped,omitempty"`
}

// Run describes one smoke result at UTC day precision.
type Run struct {
	Date            string       `json:"date"`
	Route           string       `json:"route"`
	Model           string       `json:"model"`
	Result          string       `json:"result"`
	FailureClass    FailureClass `json:"failureClass,omitempty"`
	DurationSeconds int64        `json:"durationSeconds,omitempty"`
	// Reason is a short failure explanation, for example a condition message.
	Reason string `json:"reason,omitempty"`
}

// SwappedRow is a swapped-out model that is still within its history window.
type SwappedRow struct {
	Slot       string   `json:"slot"`
	Route      string   `json:"route"`
	Model      string   `json:"model"`
	ReplacedBy string   `json:"replacedBy,omitempty"`
	SwappedAt  string   `json:"swappedAt"`
	ExpiresAt  string   `json:"expiresAt"`
	LastRun    *LastRun `json:"lastRun"`
}

// SwappedRows returns locked rows for history records that have not expired
// on today (YYYY-MM-DD). A record expires on its expiresAt day.
func SwappedRows(history []Record, today string) []SwappedRow {
	var rows []SwappedRow
	for _, r := range history {
		if r.ExpiresAt <= today {
			continue
		}
		route, _, err := splitSlot(r.Slot)
		if err != nil {
			continue
		}
		rows = append(rows, SwappedRow{
			Slot: r.Slot, Route: route, Model: r.Model, ReplacedBy: r.ReplacedBy,
			SwappedAt: r.SwappedAt, ExpiresAt: r.ExpiresAt, LastRun: r.LastRun,
		})
	}
	return rows
}

// Failed reports how many results failed.
func (s Summary) Failed() int {
	n := 0
	for _, r := range s.Results {
		if r.Result != ResultPassed {
			n++
		}
	}
	return n
}

// Markdown renders a single route x model table. Swapped models appear as
// locked rows after the active results.
func (s Summary) Markdown() string {
	var b strings.Builder
	b.WriteString("# Agentic OLS model smoke\n\n")
	fmt.Fprintf(&b, "- Generated: %s\n", orDash(s.GeneratedAt))
	fmt.Fprintf(&b, "- Operator commit: %s\n", orDash(s.OperatorCommit))
	if len(s.RouteFilter) > 0 {
		fmt.Fprintf(&b, "- **Partial run:** limited to routes %s (E2E_SMOKE_ROUTES)\n", strings.Join(s.RouteFilter, ", "))
	}
	fmt.Fprintf(&b, "- Results: %d passed, %d failed\n\n", len(s.Results)-s.Failed(), s.Failed())
	b.WriteString("| Route | Model | Result | Failure class | Duration | Date | Notes |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, r := range s.Results {
		row(&b, r.Route, r.Model, r.Result, string(r.FailureClass), duration(r), r.Date, r.Reason)
	}
	for _, r := range s.Swapped {
		result, date := "locked (no run recorded)", ""
		if r.LastRun != nil {
			result, date = "locked (last run "+r.LastRun.Result+")", r.LastRun.Date
		}
		note := "swapped " + r.SwappedAt
		if r.ReplacedBy != "" {
			note += " for " + r.ReplacedBy
		}
		row(&b, r.Route, r.Model, result, "", "", date, note+", expires "+r.ExpiresAt)
	}
	if s.ModelVersions != "" {
		b.WriteString("\n## Model versions\n\n```yaml\n")
		b.WriteString(strings.TrimRight(s.ModelVersions, "\n"))
		b.WriteString("\n```\n")
	}
	return b.String()
}

func row(b *strings.Builder, cells ...string) {
	for i, c := range cells {
		c = strings.ReplaceAll(strings.ReplaceAll(c, "|", `\|`), "\n", " ")
		cells[i] = orDash(strings.TrimSpace(c))
	}
	fmt.Fprintf(b, "| %s |\n", strings.Join(cells, " | "))
}

func duration(r Run) string {
	if r.DurationSeconds <= 0 {
		return ""
	}
	return fmt.Sprintf("%dm%02ds", r.DurationSeconds/60, r.DurationSeconds%60)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
