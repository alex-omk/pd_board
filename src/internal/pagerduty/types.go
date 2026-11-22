package pagerduty

import (
	"encoding/json"
	"time"
)

const (
	StatusTriggered    = "triggered"
	StatusAcknowledged = "acknowledged"
	StatusResolved     = "resolved"

	UrgencyHigh = "high"
	UrgencyLow  = "low"
)

// Reference is the common shape of PagerDuty object references
// (users, services, teams, escalation policies, ...).
type Reference struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Summary string `json:"summary"`
	Self    string `json:"self"`
	HTMLURL string `json:"html_url"`
}

type Assignment struct {
	At       time.Time `json:"at"`
	Assignee Reference `json:"assignee"`
}

type Acknowledgement struct {
	At           time.Time `json:"at"`
	Acknowledger Reference `json:"acknowledger"`
}

type Priority struct {
	Reference
	Name string `json:"name"`
}

type AlertCounts struct {
	All       int `json:"all"`
	Triggered int `json:"triggered"`
	Resolved  int `json:"resolved"`
}

type IncidentType struct {
	Name string `json:"name"`
}

// Incident holds the subset of the PagerDuty incident model the board uses.
type Incident struct {
	ID                 string            `json:"id"`
	Summary            string            `json:"summary"`
	HTMLURL            string            `json:"html_url"`
	IncidentNumber     int               `json:"incident_number"`
	Title              string            `json:"title"`
	Description        string            `json:"description"`
	Status             string            `json:"status"`
	Urgency            string            `json:"urgency"`
	CreatedAt          time.Time         `json:"created_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
	LastStatusChangeAt time.Time         `json:"last_status_change_at"`
	LastStatusChangeBy *Reference        `json:"last_status_change_by"`
	ResolvedAt         *time.Time        `json:"resolved_at"`
	IncidentKey        string            `json:"incident_key"`
	Service            Reference         `json:"service"`
	EscalationPolicy   *Reference        `json:"escalation_policy"`
	Teams              []Reference       `json:"teams"`
	Assignments        []Assignment      `json:"assignments"`
	AssignedVia        string            `json:"assigned_via"`
	Acknowledgements   []Acknowledgement `json:"acknowledgements"`
	Priority           *Priority         `json:"priority"`
	AlertCounts        AlertCounts       `json:"alert_counts"`
	IncidentType       *IncidentType     `json:"incident_type"`
}

type Alert struct {
	ID          string     `json:"id"`
	Summary     string     `json:"summary"`
	HTMLURL     string     `json:"html_url"`
	CreatedAt   time.Time  `json:"created_at"`
	Status      string     `json:"status"`
	Severity    string     `json:"severity"`
	AlertKey    string     `json:"alert_key"`
	Suppressed  bool       `json:"suppressed"`
	Service     Reference  `json:"service"`
	Integration *Reference `json:"integration"`
	Body        *AlertBody `json:"body"`
}

type AlertBody struct {
	// Details is whatever the monitoring tool sent: usually an object, sometimes a string.
	Details  json.RawMessage `json:"details"`
	Contexts []Context       `json:"contexts"`
}

// Context is a link or image attached to an alert.
type Context struct {
	Type string `json:"type"` // "link" or "image"
	Href string `json:"href"`
	Src  string `json:"src"`
	Text string `json:"text"`
}

type Note struct {
	ID        string    `json:"id"`
	User      Reference `json:"user"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

type LogEntry struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	Summary   string     `json:"summary"`
	CreatedAt time.Time  `json:"created_at"`
	Agent     *Reference `json:"agent"`
	Note      string     `json:"note"`
}
