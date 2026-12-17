package ai

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// SharedUser owns scheduled reports: everyone who may use the assistant can
// read them, and a follow-up question continues in a private copy.
const SharedUser = "@scheduled"

// ReportType is a kind of AI report.
type ReportType struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Window      int64  `json:"window"` // default period, seconds
	prompt      string
}

// ReportTypes lists the reports the assistant can write.
var ReportTypes = []ReportType{
	{
		ID: "summary", Name: "Infrastructure summary", Window: 86400,
		Description: "The state of every node: alerts, anomalies, resource use, incidents and what to do next.",
		prompt: `Write an infrastructure health report.

Cover, in this order:
1. **Summary**: three to five sentences an on-call engineer can read in thirty seconds: is everything healthy, what needs attention, what changed.
2. **Nodes**: a table of the nodes with status (online/offline), raised alerts, peak CPU and memory use, and anything unusual. Mention nodes that went offline or appeared.
3. **Alerts**: currently raised alerts, and the alert activity of the period (most frequent, longest, critical ones), from the alert history.
4. **Anomalies**: the metrics and nodes with the highest anomaly rates, and when they happened.
5. **Resources**: notable peaks and trends of CPU, memory, disk space, disk I/O and network, with values and times.
6. **Incidents**: a short timeline of anything that looks like an incident, with the likely cause.
7. **Recommendations**: prioritized, concrete actions.`,
	},
	{
		ID: "performance", Name: "Performance optimization", Window: 86400,
		Description: "Bottlenecks and tuning opportunities across CPU, memory, storage, network and applications.",
		prompt: `Write a performance optimization report: find bottlenecks and the changes that would improve performance or efficiency.

Examine, on every node:
- CPU: utilization by type (user, system, iowait, steal, softirq), load versus cores, CPU pressure (PSI) if collected, context switches.
- Memory: available memory, swap activity, page faults, memory pressure, OOM kills.
- Storage: disk utilization, latency (await), queue depth, IOPS, I/O pressure.
- Network: throughput versus link speed, errors, drops, TCP retransmits, connection states.
- Applications and services: the top processes and applications by CPU, memory and I/O (apps.* and cgroup contexts, and the processes function), and any database or web server metrics that are collected.

For each finding give the evidence (metric, node, values, times), the impact, and a specific recommendation with the expected effect (configuration lines or commands where possible). Rank the findings by impact. Also say which resources are clearly over-provisioned.`,
	},
	{
		ID: "capacity", Name: "Capacity planning", Window: 7 * 86400,
		Description: "Usage trends and when disks, memory, CPU or network will run out.",
		prompt: `Write a capacity planning report.

For disk space (every filesystem), memory, CPU, network bandwidth and, if collected, application limits (database connections, file descriptors, conntrack, PIDs):
- current usage, peak usage and headroom;
- the growth trend over the period (query_metric returns trend_per_day; use long windows);
- the projected time until exhaustion, or until 80% use, at the current rate.

Present a table sorted by urgency, flag anything projected to reach 80% within 30 days or 100% within 90 days, and recommend actions (expand, clean up, archive, rebalance, set retention, right-size over-provisioned nodes). State the assumptions behind each projection; do not extrapolate from fewer than a few hours of data.`,
	},
	{
		ID: "anomalies", Name: "Anomaly analysis", Window: 86400,
		Description: "What the machine-learning models flagged, grouped into incidents, with likely causes.",
		prompt: `Write an anomaly analysis report from the machine-learning anomaly detection.

1. Find the nodes and metrics with the highest anomaly rates in the period (find_anomalies).
2. Group anomalies that happened at the same time into incidents. For each incident find its time window and use correlate_metrics on that window to see which metrics moved together.
3. For each incident: what happened, which node and subsystem, the likely root cause, whether alerts fired, and whether it looks benign (backups, scheduled jobs, deploys, restarts) or needs action.
4. Note metrics that are anomalous all the time (the model may still be learning, or the workload is irregular).
5. Recommend follow-ups and any alerts worth adding.`,
	},
	{
		ID: "alerts", Name: "Alert review", Window: 7 * 86400,
		Description: "Noisy, flapping and stuck alerts, with tuning suggestions and missing coverage.",
		prompt: `Write an alert review: make alerting quieter and more useful.

1. From the alert history, list the alerts by number of status changes and by time spent raised, per node.
2. Identify noisy or flapping alerts (many transitions, short raised periods, raised and cleared repeatedly) and alerts stuck raised or UNDEFINED for a long time.
3. For each problem alert, read its definition and the metric it watches over the period, then propose a concrete change: thresholds, hysteresis, the lookup window, delays (delay: up/down), or disabling it on hosts where it does not apply. Give the changed configuration lines.
4. List important metrics that have no alert and probably should (by what is collected here), with a proposed definition.
5. Summarize the expected effect on notification volume.`,
	},
}

// ReportTypeByID returns a report type.
func ReportTypeByID(id string) (ReportType, bool) {
	for _, t := range ReportTypes {
		if t.ID == id {
			return t, true
		}
	}
	return ReportType{}, false
}

// ReportRequest asks for a report.
type ReportRequest struct {
	Type         string `json:"type"`
	Window       int64  `json:"window,omitempty"` // seconds before now; default per type
	Nodes        string `json:"nodes,omitempty"`  // hostnames or a simple pattern
	Instructions string `json:"instructions,omitempty"`
	Schedule     string `json:"-"` // set for scheduled runs
}

func windowName(sec int64) string {
	switch {
	case sec%(7*86400) == 0 && sec >= 7*86400:
		if sec == 7*86400 {
			return "the last 7 days"
		}
		return fmt.Sprintf("the last %d weeks", sec/(7*86400))
	case sec%86400 == 0:
		if sec == 86400 {
			return "the last 24 hours"
		}
		return fmt.Sprintf("the last %d days", sec/86400)
	case sec%3600 == 0:
		if sec == 3600 {
			return "the last hour"
		}
		return fmt.Sprintf("the last %d hours", sec/3600)
	}
	return fmt.Sprintf("the last %d minutes", sec/60)
}

// Report writes a report as a conversation of kind "report".
func (a *Assistant) Report(ctx context.Context, c Caller, rr ReportRequest, emit func(Event)) (*Conversation, error) {
	t, ok := ReportTypeByID(rr.Type)
	if !ok {
		return nil, fmt.Errorf("unknown report type %q", rr.Type)
	}
	win := rr.Window
	if win <= 0 {
		win = t.Window
	}
	if win < 600 {
		win = 600
	}
	if win > 400*86400 {
		win = 400 * 86400
	}
	now := time.Now().UTC()
	from := now.Add(-time.Duration(win) * time.Second)
	var b strings.Builder
	b.WriteString(t.prompt)
	fmt.Fprintf(&b, "\n\nPeriod: %s, from %s to %s UTC (after=%d, before=%d).", windowName(win), from.Format("2006-01-02 15:04"), now.Format("2006-01-02 15:04"), from.Unix(), now.Unix())
	if n := strings.TrimSpace(rr.Nodes); n != "" {
		fmt.Fprintf(&b, "\nScope: only the nodes matching %q (hostnames or a pattern; * is a wildcard).", n)
	} else {
		b.WriteString("\nScope: all nodes.")
	}
	if in := strings.TrimSpace(rr.Instructions); in != "" {
		fmt.Fprintf(&b, "\n\nAdditional instructions from the user:\n%s", in)
	}
	b.WriteString("\n\nInvestigate with the tools first, then write the report in Markdown, starting with a level-1 heading. It is read as a standalone document (it may be sent by email or chat), so do not address the user conversationally and do not ask questions at the end.")
	title := fmt.Sprintf("%s — %s", t.Name, windowName(win))
	if rr.Schedule != "" {
		title = fmt.Sprintf("%s — %s", t.Name, now.Format("2006-01-02"))
	}
	return a.Ask(ctx, c, Request{Message: b.String(), Kind: "report", Report: t.ID, Title: title, After: from.Unix(), Before: now.Unix()}, emit)
}

// Schedule runs a report periodically and delivers it.
type Schedule struct {
	ID           string   `yaml:"id" json:"id"`
	Name         string   `yaml:"name" json:"name,omitempty"`
	Type         string   `yaml:"type" json:"type"`
	Every        string   `yaml:"every" json:"every"`                         // daily | weekly | monthly
	At           string   `yaml:"at" json:"at"`                               // HH:MM, the agent's local time
	Weekday      string   `yaml:"weekday" json:"weekday,omitempty"`           // weekly: monday..sunday
	Day          int      `yaml:"day" json:"day,omitempty"`                   // monthly: 1-28
	Window       int64    `yaml:"window" json:"window,omitempty"`             // seconds; default: the schedule period
	Nodes        string   `yaml:"nodes" json:"nodes,omitempty"`               // pattern on hostnames
	Instructions string   `yaml:"instructions" json:"instructions,omitempty"` // extra focus
	Channels     []string `yaml:"channels" json:"channels,omitempty"`         // notification channel ids or names
	Enabled      bool     `yaml:"enabled" json:"enabled"`
	Source       string   `yaml:"-" json:"source,omitempty"` // config | ui
}

var weekdays = map[string]time.Weekday{"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday,
	"thursday": time.Thursday, "friday": time.Friday, "saturday": time.Saturday,
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

// Validate checks the schedule and fills defaults.
func (s *Schedule) Validate() error {
	if _, ok := ReportTypeByID(s.Type); !ok {
		return fmt.Errorf("unknown report type %q", s.Type)
	}
	s.Every = strings.ToLower(strings.TrimSpace(s.Every))
	switch s.Every {
	case "", "daily":
		s.Every = "daily"
	case "weekly":
		if s.Weekday == "" {
			s.Weekday = "monday"
		}
		if _, ok := weekdays[strings.ToLower(s.Weekday)]; !ok {
			return fmt.Errorf("unknown weekday %q", s.Weekday)
		}
		s.Weekday = strings.ToLower(s.Weekday)
	case "monthly":
		if s.Day == 0 {
			s.Day = 1
		}
		if s.Day < 1 || s.Day > 28 {
			return fmt.Errorf("day must be 1-28")
		}
	default:
		return fmt.Errorf("every must be daily, weekly or monthly")
	}
	if s.At == "" {
		s.At = "07:00"
	}
	if _, err := time.Parse("15:04", s.At); err != nil {
		return fmt.Errorf("at must be HH:MM")
	}
	if s.Window < 0 {
		return fmt.Errorf("window must be positive")
	}
	return nil
}

func (s *Schedule) period() int64 {
	switch s.Every {
	case "weekly":
		return 7 * 86400
	case "monthly":
		return 30 * 86400
	}
	return 86400
}

func (s *Schedule) matches(t time.Time) bool {
	switch s.Every {
	case "weekly":
		return t.Weekday() == weekdays[s.Weekday]
	case "monthly":
		return t.Day() == s.Day
	}
	return true
}

func (s *Schedule) on(day time.Time) time.Time {
	at, _ := time.Parse("15:04", s.At)
	return time.Date(day.Year(), day.Month(), day.Day(), at.Hour(), at.Minute(), 0, 0, day.Location())
}

// Prev returns the latest scheduled time at or before now.
func (s *Schedule) Prev(now time.Time) time.Time {
	for i := 0; i < 62; i++ {
		if t := s.on(now.AddDate(0, 0, -i)); !t.After(now) && s.matches(t) {
			return t
		}
	}
	return time.Time{}
}

// Next returns the first scheduled time after now.
func (s *Schedule) Next(now time.Time) time.Time {
	for i := 0; i < 62; i++ {
		if t := s.on(now.AddDate(0, 0, i)); t.After(now) && s.matches(t) {
			return t
		}
	}
	return time.Time{}
}

// Run records one scheduled run.
type Run struct {
	Schedule     string `json:"schedule"`
	When         int64  `json:"when"`
	Conversation string `json:"conversation,omitempty"`
	Error        string `json:"error,omitempty"`
	Delivered    int    `json:"delivered,omitempty"`
	Failed       int    `json:"failed,omitempty"`
}

// Scheduler runs scheduled reports.
type Scheduler struct {
	A         *Assistant
	Schedules func() []Schedule
	// Deliver sends a finished report to the schedule's channels.
	Deliver func(s Schedule, c *Conversation) (sent, failed int)
	// Runs loads and saves the run history (persisted by the caller).
	LoadRuns func() map[string]Run
	SaveRuns func(map[string]Run)
	// Caller runs the tools of scheduled reports.
	Caller Caller

	mu      sync.Mutex
	running map[string]bool
}

// LastRuns returns the last run of each schedule.
func (sc *Scheduler) LastRuns() map[string]Run {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.LoadRuns == nil {
		return map[string]Run{}
	}
	return sc.LoadRuns()
}

// Loop checks the schedules every minute until ctx ends.
func (sc *Scheduler) Loop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		sc.tick(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (sc *Scheduler) tick(now time.Time) {
	if ok, _ := sc.A.Ready(); !ok {
		return
	}
	runs := sc.LastRuns()
	for _, s := range sc.Schedules() {
		if !s.Enabled || s.Validate() != nil {
			continue
		}
		due := s.Prev(now)
		if due.IsZero() || now.Sub(due) > time.Hour {
			continue // missed by more than an hour (agent down): wait for the next one
		}
		if r, ok := runs[s.ID]; ok && r.When >= due.Unix() {
			continue
		}
		go sc.RunNow(s)
	}
}

// RunNow runs a schedule immediately (in the caller's goroutine).
func (sc *Scheduler) RunNow(s Schedule) Run {
	sc.mu.Lock()
	if sc.running == nil {
		sc.running = map[string]bool{}
	}
	if sc.running[s.ID] {
		sc.mu.Unlock()
		return Run{Schedule: s.ID, When: time.Now().Unix(), Error: "already running"}
	}
	sc.running[s.ID] = true
	sc.mu.Unlock()
	defer func() {
		sc.mu.Lock()
		delete(sc.running, s.ID)
		sc.mu.Unlock()
	}()

	run := Run{Schedule: s.ID, When: time.Now().Unix()}
	sc.save(run) // mark as started so a restart does not run it twice
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	win := s.Window
	if win <= 0 {
		win = s.period()
	}
	c := sc.Caller
	c.User = SharedUser
	conv, err := sc.A.Report(ctx, c, ReportRequest{Type: s.Type, Window: win, Nodes: s.Nodes, Instructions: s.Instructions, Schedule: s.ID}, func(Event) {})
	if conv != nil {
		run.Conversation = conv.ID
	}
	if err != nil {
		run.Error = err.Error()
		log.Printf("ai: scheduled report %s failed: %v", s.ID, err)
	} else if sc.Deliver != nil && len(s.Channels) > 0 {
		run.Delivered, run.Failed = sc.Deliver(s, conv)
	}
	sc.save(run)
	return run
}

func (sc *Scheduler) save(r Run) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.LoadRuns == nil || sc.SaveRuns == nil {
		return
	}
	runs := sc.LoadRuns()
	if runs == nil {
		runs = map[string]Run{}
	}
	runs[r.Schedule] = r
	sc.SaveRuns(runs)
}

// ReportText is the report's Markdown: the final answer of its last turn.
func ReportText(c *Conversation) string {
	for i := len(c.Turns) - 1; i >= 0; i-- {
		t := c.Turns[i]
		if t.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(t.Text)
		// the report starts at its heading; text before it is narration between tool calls
		if j := strings.Index(txt, "\n# "); j >= 0 && !strings.HasPrefix(txt, "# ") {
			txt = txt[j+1:]
		}
		return txt
	}
	return ""
}
