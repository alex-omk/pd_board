// Package groups defines incident groups: each one is a title pattern whose
// matching incidents are shown together (own tab or collapsible row). Groups
// are personal; they are stored per user by package profiles. Store here is
// an in-memory implementation used in tests.
package groups

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const MaxNameLen = 40

var idRe = regexp.MustCompile(`^[a-f0-9]{8}$`)

// ValidID reports whether id looks like a group ID.
func ValidID(id string) bool { return idRe.MatchString(id) }

type Group struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Pattern   string    `json:"pattern"`
	CreatedAt time.Time `json:"created_at"`

	re *regexp.Regexp
}

// Matches reports whether an incident title matches the group's pattern.
func (g Group) Matches(title string) bool { return g.re != nil && g.re.MatchString(title) }

// Compile turns a title pattern into a regexp. "*" matches any text and "|"
// separates alternatives ("*aws*|*gcp*" = contains aws or gcp); everything
// else is literal. Matching is case-insensitive and covers the whole title.
func Compile(pattern string) (*regexp.Regexp, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, errors.New("pattern is empty")
	}
	var alts []string
	for _, alt := range strings.Split(pattern, "|") {
		alt = strings.TrimSpace(alt)
		if alt == "" {
			return nil, errors.New("pattern has an empty alternative around |")
		}
		if strings.Trim(alt, "* ") == "" {
			return nil, fmt.Errorf("%q is too broad: it would match every incident", alt)
		}
		parts := strings.Split(alt, "*")
		for i, p := range parts {
			parts[i] = regexp.QuoteMeta(p)
		}
		alts = append(alts, strings.Join(parts, ".*"))
	}
	return regexp.Compile(`(?is)^(?:` + strings.Join(alts, "|") + `)$`)
}

var tokenRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// Suggest proposes a pattern and a tab name for an incident title: every
// word that contains a digit (counts, percentages, host numbers, IDs) becomes
// "*". "Disk usage 85% on logs-node-07" -> "Disk usage *% on logs-node-*".
func Suggest(title string) (pattern, name string) {
	pattern = tokenRe.ReplaceAllStringFunc(title, func(tok string) string {
		if strings.IndexFunc(tok, unicode.IsDigit) >= 0 {
			return "*"
		}
		return tok
	})
	pattern = strings.TrimSpace(pattern)

	// Name: the words before the first wildcard or punctuation, up to 3.
	var words []string
	for _, w := range strings.Fields(pattern) {
		if strings.ContainsAny(w, "*:()[]{}<>|=/\\,;") || len(words) == 3 {
			break
		}
		words = append(words, w)
	}
	name = strings.Join(words, " ")
	if name == "" {
		name = "Group"
	}
	if len([]rune(name)) > MaxNameLen {
		name = string([]rune(name)[:MaxNameLen])
	}
	return pattern, name
}

// Validate trims and checks a group's name and pattern.
func Validate(name, pattern string) (string, string, error) {
	name, pattern, _, err := validate(name, pattern)
	return name, pattern, err
}

func validate(name, pattern string) (string, string, *regexp.Regexp, error) {
	name, pattern = strings.TrimSpace(name), strings.TrimSpace(pattern)
	if name == "" {
		return "", "", nil, errors.New("group name is empty")
	}
	if len([]rune(name)) > MaxNameLen {
		return "", "", nil, fmt.Errorf("group name is longer than %d characters", MaxNameLen)
	}
	re, err := Compile(pattern)
	if err != nil {
		return "", "", nil, err
	}
	return name, pattern, re, nil
}

// NewID returns a random group ID.
func NewID() string {
	var b [4]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Restore rebuilds a stored group (compiling its pattern).
func Restore(id, name, pattern string, createdAt time.Time) (Group, error) {
	re, err := Compile(pattern)
	if err != nil {
		return Group{}, fmt.Errorf("group %s: %w", id, err)
	}
	return Group{ID: id, Name: name, Pattern: pattern, CreatedAt: createdAt, re: re}, nil
}

// Draft builds an unsaved group with the given ID and pattern, e.g. to preview
// which incidents a new or edited pattern would collect.
func Draft(id, pattern string) (Group, error) {
	re, err := Compile(pattern)
	if err != nil {
		return Group{}, err
	}
	return Group{ID: id, Pattern: strings.TrimSpace(pattern), re: re}, nil
}

// ErrNotFound is returned when editing a group that doesn't exist (anymore).
var ErrNotFound = errors.New("group not found")

// Store keeps one user's groups in memory, in creation order.
type Store struct {
	now func() time.Time

	mu    sync.RWMutex
	items []Group
}

func NewStore() *Store { return &Store{now: time.Now} }

// All returns the groups in creation order.
func (s *Store) All() ([]Group, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.items), nil
}

func (s *Store) Add(name, pattern string) (Group, error) {
	name, pattern, re, err := validate(name, pattern)
	if err != nil {
		return Group{}, err
	}
	g := Group{ID: NewID(), Name: name, Pattern: pattern, CreatedAt: s.now().UTC(), re: re}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, g)
	return g, nil
}

// Update changes a group's name and pattern; it keeps its place in the order.
func (s *Store) Update(id, name, pattern string) (Group, error) {
	name, pattern, re, err := validate(name, pattern)
	if err != nil {
		return Group{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.items, func(g Group) bool { return g.ID == id })
	if i < 0 {
		return Group{}, ErrNotFound
	}
	s.items[i].Name, s.items[i].Pattern, s.items[i].re = name, pattern, re
	return s.items[i], nil
}

// Remove deletes a group; its incidents go back to the regular tabs.
func (s *Store) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.IndexFunc(s.items, func(g Group) bool { return g.ID == id }); i >= 0 {
		s.items = slices.Delete(s.items, i, i+1)
	}
	return nil
}
