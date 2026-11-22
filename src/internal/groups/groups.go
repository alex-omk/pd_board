// Package groups keeps user-defined incident groups: each one is a title
// pattern whose matching incidents are shown in their own board tab.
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

	"pdboard/internal/jsonfile"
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

// Store holds groups in creation order and persists them to a JSON file.
type Store struct {
	path string // empty = in-memory only
	now  func() time.Time

	mu    sync.RWMutex
	items []Group
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, now: time.Now}
	if path == "" {
		return s, nil
	}
	exists, err := jsonfile.Load(path, &s.items)
	if err != nil {
		return nil, fmt.Errorf("groups: %w", err)
	}
	for i := range s.items {
		if s.items[i].re, err = Compile(s.items[i].Pattern); err != nil {
			return nil, fmt.Errorf("groups: %q: %w", s.items[i].Pattern, err)
		}
	}
	if !exists {
		return s, s.save()
	}
	return s, nil
}

func (s *Store) Persistent() bool { return s.path != "" }

// All returns the groups in creation order.
func (s *Store) All() []Group {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.items)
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

// Draft builds an unsaved group with the given ID and pattern, e.g. to preview
// which incidents a new or edited pattern would collect.
func Draft(id, pattern string) (Group, error) {
	re, err := Compile(pattern)
	if err != nil {
		return Group{}, err
	}
	return Group{ID: id, Pattern: strings.TrimSpace(pattern), re: re}, nil
}

func (s *Store) Add(name, pattern string) (Group, error) {
	name, pattern, re, err := validate(name, pattern)
	if err != nil {
		return Group{}, err
	}
	var b [4]byte
	rand.Read(b[:])
	g := Group{ID: hex.EncodeToString(b[:]), Name: name, Pattern: pattern, CreatedAt: s.now().UTC(), re: re}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, g)
	if err := s.save(); err != nil {
		s.items = s.items[:len(s.items)-1]
		return Group{}, err
	}
	return g, nil
}

// ErrNotFound is returned when editing a group that doesn't exist (anymore).
var ErrNotFound = errors.New("group not found")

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
	prev := s.items[i]
	s.items[i].Name, s.items[i].Pattern, s.items[i].re = name, pattern, re
	if err := s.save(); err != nil {
		s.items[i] = prev
		return Group{}, err
	}
	return s.items[i], nil
}

// Remove deletes a group; its incidents go back to the regular tabs.
func (s *Store) Remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.items, func(g Group) bool { return g.ID == id })
	if i < 0 {
		return nil
	}
	prev := slices.Clone(s.items)
	s.items = slices.Delete(s.items, i, i+1)
	if err := s.save(); err != nil {
		s.items = prev
		return err
	}
	return nil
}

func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	items := s.items
	if items == nil {
		items = []Group{}
	}
	if err := jsonfile.Save(s.path, items); err != nil {
		return fmt.Errorf("groups: %w", err)
	}
	return nil
}
