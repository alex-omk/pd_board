package board

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"pdboard/internal/pagerduty"
)

const detailTimeFormat = "2006-01-02 15:04:05"

type linkView struct {
	Name, URL string
}

type timedLinkView struct {
	Link linkView
	At   string
}

type kvView struct {
	Key, Value string
	Pre        bool // render preformatted (JSON or multi-line text)
}

type alertView struct {
	Summary     string
	URL         string
	Status      string
	Severity    string
	Created     string
	Service     linkView
	Integration string
	AlertKey    string
	Suppressed  bool
	Links       []linkView
	Details     []kvView
	DetailsRaw  string
}

type noteView struct {
	Author, Created, Content string
}

type logView struct {
	Time, Kind, Summary, Note string
}

type incidentView struct {
	ErrorTitle string
	Error      string

	ActionsEnabled  bool // Acknowledge / Resolve / Snooze next to "Open in PagerDuty"
	ReassignEnabled bool // and Reassign

	ID              string
	Number          int
	Title           string
	Description     string
	URL             string
	Status          string
	Until, UntilISO string // when PagerDuty triggers it again, as in the row
	Urgency         string
	Priority        string
	IncidentType    string

	Service          linkView
	EscalationPolicy *linkView
	Teams            []linkView
	Assignees        []timedLinkView
	AssigneeIDs      []string // PagerDuty user IDs, for the Reassign picker
	AssignedVia      string
	Acks             []timedLinkView

	Created      string
	CreatedAge   string
	LastChange   string
	LastChangeBy string
	Resolved     string
	IncidentKey  string
	AlertCounts  pagerduty.AlertCounts

	Alerts     []alertView
	AlertsMore bool
	AlertsErr  string
	Notes      []noteView
	NotesErr   string
	Log        []logView
	LogMore    bool
	LogErr     string

	FetchedAt string
}

func link(r pagerduty.Reference) linkView { return linkView{Name: r.Summary, URL: r.HTMLURL} }

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func buildIncidentView(d Details, loc *time.Location, now time.Time) incidentView {
	inc := d.Incident
	ts := func(t time.Time) string { return t.In(loc).Format(detailTimeFormat) }

	v := incidentView{
		ID:          inc.ID,
		Number:      inc.IncidentNumber,
		Title:       inc.Title,
		URL:         inc.HTMLURL,
		Status:      inc.Status,
		Urgency:     inc.Urgency,
		Service:     link(inc.Service),
		AssignedVia: strings.ReplaceAll(inc.AssignedVia, "_", " "),
		Created:     ts(inc.CreatedAt),
		CreatedAge:  humanAge(now.Sub(inc.CreatedAt)),
		IncidentKey: inc.IncidentKey,
		AlertCounts: inc.AlertCounts,
		AlertsMore:  d.AlertsMore,
		AlertsErr:   errString(d.AlertsErr),
		NotesErr:    errString(d.NotesErr),
		LogMore:     d.LogMore,
		LogErr:      errString(d.LogErr),
		FetchedAt:   d.FetchedAt.In(loc).Format("15:04:05"),
	}
	if at := inc.TriggersAgainAt(); !at.IsZero() {
		v.Until, v.UntilISO = untilLabel(at, loc, now), at.Format(time.RFC3339)
	}
	if v.Title == "" {
		v.Title = inc.Summary
	}
	if inc.Description != "" && inc.Description != v.Title {
		v.Description = inc.Description
	}
	if inc.Priority != nil {
		v.Priority = cmp.Or(inc.Priority.Name, inc.Priority.Summary)
	}
	if inc.IncidentType != nil {
		v.IncidentType = inc.IncidentType.Name
	}
	if inc.EscalationPolicy != nil && inc.EscalationPolicy.Summary != "" {
		ep := link(*inc.EscalationPolicy)
		v.EscalationPolicy = &ep
	}
	for _, t := range inc.Teams {
		v.Teams = append(v.Teams, link(t))
	}
	for _, a := range inc.Assignments {
		v.Assignees = append(v.Assignees, timedLinkView{Link: link(a.Assignee), At: ts(a.At)})
		v.AssigneeIDs = append(v.AssigneeIDs, a.Assignee.ID)
	}
	for _, a := range inc.Acknowledgements {
		v.Acks = append(v.Acks, timedLinkView{Link: link(a.Acknowledger), At: ts(a.At)})
	}
	if !inc.LastStatusChangeAt.IsZero() {
		v.LastChange = ts(inc.LastStatusChangeAt)
	}
	if inc.LastStatusChangeBy != nil {
		v.LastChangeBy = inc.LastStatusChangeBy.Summary
	}
	if inc.ResolvedAt != nil {
		v.Resolved = ts(*inc.ResolvedAt)
	}

	for _, a := range d.Alerts {
		av := alertView{
			Summary:    a.Summary,
			URL:        a.HTMLURL,
			Status:     a.Status,
			Severity:   a.Severity,
			Created:    ts(a.CreatedAt),
			Service:    link(a.Service),
			AlertKey:   a.AlertKey,
			Suppressed: a.Suppressed,
		}
		if a.Integration != nil {
			av.Integration = a.Integration.Summary
		}
		if a.Body != nil {
			for _, c := range a.Body.Contexts {
				href := cmp.Or(c.Href, c.Src)
				if href != "" {
					av.Links = append(av.Links, linkView{Name: cmp.Or(c.Text, href), URL: href})
				}
			}
			av.Details, av.DetailsRaw = renderDetails(a.Body.Details)
		}
		v.Alerts = append(v.Alerts, av)
	}

	notes := slices.Clone(d.Notes) // newest first, like alerts
	slices.SortStableFunc(notes, func(a, b pagerduty.Note) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, n := range notes {
		v.Notes = append(v.Notes, noteView{Author: n.User.Summary, Created: ts(n.CreatedAt), Content: n.Content})
	}

	log := slices.Clone(d.Log)
	slices.SortStableFunc(log, func(a, b pagerduty.LogEntry) int { return b.CreatedAt.Compare(a.CreatedAt) })
	for _, e := range log {
		v.Log = append(v.Log, logView{
			Time:    ts(e.CreatedAt),
			Kind:    strings.TrimSuffix(e.Type, "_log_entry"),
			Summary: e.Summary,
			Note:    e.Note,
		})
	}
	return v
}

// renderDetails turns an alert's free-form details into key/value rows when it
// is a JSON object, or into a single preformatted block otherwise.
func renderDetails(raw json.RawMessage) ([]kvView, string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}

	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		rows := make([]kvView, 0, len(keys))
		for _, k := range keys {
			val, pre := jsonValue(obj[k])
			rows = append(rows, kvView{Key: k, Value: val, Pre: pre})
		}
		return rows, ""
	}

	val, _ := jsonValue(raw)
	return nil, val
}

func jsonValue(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, strings.Contains(s, "\n")
	}
	var buf bytes.Buffer
	if json.Indent(&buf, raw, "", "  ") == nil {
		out := buf.String()
		return out, strings.ContainsAny(out, "\n")
	}
	return string(raw), false
}
