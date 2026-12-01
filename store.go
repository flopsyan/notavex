package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrNotFound is returned when a memo does not exist.
var ErrNotFound = errors.New("memo not found")

// ErrConflict is returned when an update names a base version that is no longer current.
var ErrConflict = errors.New("conflict")

// Memo is a single note. Labels are explicit (set by the user), never parsed
// from the text. Position orders the board: higher sorts first (top).
//
// A checklist is split into sections by its "## " subheadings, and every
// section has its own collapsible group of completed items: CompletedCollapsed
// holds the state of the leading section (the items before the first
// subheading, i.e. the whole list when it has none), CollapsedSections the
// subheading texts whose group is collapsed.
type Memo struct {
	ID                 int64      `json:"id"`
	Title              string     `json:"title"`
	Content            string     `json:"content"`
	Labels             []string   `json:"labels"`
	Images             []string   `json:"images,omitempty"`
	Pinned             bool       `json:"pinned"`
	Color              string     `json:"color"`
	Archived           bool       `json:"archived"`
	Trashed            bool       `json:"trashed"`
	Checklist          bool       `json:"checklist"`
	CompletedCollapsed bool       `json:"completedCollapsed"`
	CollapsedSections  []string   `json:"collapsedSections,omitempty"`
	Position           float64    `json:"position"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	TrashedAt          *time.Time `json:"trashedAt,omitempty"`
	// ClientID is set by a client that creates memos offline, so a retried create is not stored twice.
	ClientID string `json:"clientId,omitempty"`
}

// snapshot is the on-disk representation of the whole store.
type snapshot struct {
	NextID int64   `json:"nextId"`
	Memos  []*Memo `json:"memos"`
}

// Store is an in-memory, JSON-file-backed collection of memos. Every change is
// persisted atomically to a single file, which makes backups trivial (just copy
// the file). All exported methods are safe for concurrent use.
type Store struct {
	mu     sync.RWMutex
	path   string
	nextID int64
	memos  map[int64]*Memo
}

// NewStore opens (or creates) a JSON-backed store at path.
func NewStore(path string) (*Store, error) {
	s := &Store{
		path:   path,
		nextID: 1,
		memos:  make(map[int64]*Memo),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // fresh store
	}
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	var snap snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	if snap.NextID > s.nextID {
		s.nextID = snap.NextID
	}
	for _, m := range snap.Memos {
		s.memos[m.ID] = m
		if m.ID >= s.nextID {
			s.nextID = m.ID + 1
		}
	}
	s.migratePositions(snap.Memos)
	return nil
}

// migratePositions assigns positions to legacy snapshots that predate the
// Position field. If there is at least one memo and every memo has Position==0,
// we reconstruct the old "newest first" order by sorting on CreatedAt (then ID)
// ascending and numbering oldest=1 … newest=highest. This runs in memory only;
// the new values are persisted on the next change.
func (s *Store) migratePositions(memos []*Memo) {
	if len(memos) == 0 {
		return
	}
	for _, m := range memos {
		if m.Position != 0 {
			return // already positioned
		}
	}
	ordered := slices.Clone(memos)
	slices.SortFunc(ordered, func(a, b *Memo) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c // oldest first
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for i, m := range ordered {
		m.Position = float64(i + 1)
	}
}

// save writes the current state to disk atomically (write to a temp file in the
// same directory, fsync, then rename). Callers must hold s.mu.
func (s *Store) save() error {
	snap := snapshot{NextID: s.nextID, Memos: make([]*Memo, 0, len(s.memos))}
	for _, m := range s.memos {
		snap.Memos = append(snap.Memos, m)
	}
	slices.SortFunc(snap.Memos, func(a, b *Memo) int { return cmp.Compare(a.ID, b.ID) })

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, data, 0o600)
}

// normalizeLabels cleans a user-supplied label list: it trims each entry, drops
// empties, dedupes case-insensitively (keeping the first occurrence's casing),
// truncates each label to 64 runes and caps the slice at 50 labels. Input order
// is preserved after dedupe. It returns nil when nothing remains.
func normalizeLabels(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, raw := range in {
		label := strings.TrimSpace(raw)
		if label == "" {
			continue
		}
		if r := []rune(label); len(r) > 64 {
			label = string(r[:64])
		}
		key := strings.ToLower(label)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, label)
		if len(out) >= 50 {
			break
		}
	}
	return out
}

// normalizeImages returns a clean copy of an image list: trimmed, with empty
// entries dropped. Format and size are validated at the HTTP layer. Returns nil
// when nothing remains.
func normalizeImages(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneMemo(m *Memo) *Memo {
	c := *m
	if m.Labels != nil {
		c.Labels = slices.Clone(m.Labels)
	}
	if m.Images != nil {
		c.Images = slices.Clone(m.Images)
	}
	if m.CollapsedSections != nil {
		c.CollapsedSections = slices.Clone(m.CollapsedSections)
	}
	if m.TrashedAt != nil {
		t := *m.TrashedAt
		c.TrashedAt = &t
	}
	return &c
}

// maxPosition returns the highest Position over all memos (0 if there are none).
// Callers must hold s.mu.
func (s *Store) maxPosition() float64 {
	var max float64
	for _, m := range s.memos {
		if m.Position > max {
			max = m.Position
		}
	}
	return max
}

// NewMemo carries the fields accepted when creating a memo.
type NewMemo struct {
	Title     string
	Content   string
	Color     string
	Labels    []string
	Checklist bool
	Images    []string
	ClientID  string
}

// Create stores a new memo and returns it. A ClientID that is already stored
// returns that memo instead, so a client may safely retry a create.
func (s *Store) Create(in NewMemo) (*Memo, error) {
	title := strings.TrimSpace(in.Title)
	content := strings.TrimSpace(in.Content)
	images := normalizeImages(in.Images)
	if title == "" && content == "" && len(images) == 0 {
		return nil, errors.New("title, content or image required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if in.ClientID != "" {
		for _, m := range s.memos {
			if m.ClientID == in.ClientID {
				return cloneMemo(m), nil
			}
		}
	}

	now := time.Now().UTC()
	m := &Memo{
		ID:        s.nextID,
		Title:     title,
		Content:   content,
		Labels:    normalizeLabels(in.Labels),
		Images:    images,
		Color:     in.Color,
		Checklist: in.Checklist,
		Position:  s.maxPosition() + 1,
		CreatedAt: now,
		UpdatedAt: now,
		ClientID:  in.ClientID,
	}
	s.memos[m.ID] = m
	s.nextID++

	if err := s.save(); err != nil {
		delete(s.memos, m.ID) // roll back to stay consistent with disk
		s.nextID--
		return nil, err
	}
	return cloneMemo(m), nil
}

// UpdateMemo carries the partially-updatable fields of a memo. Only the non-nil
// fields are applied. A non-nil BaseUpdatedAt must equal the memo's UpdatedAt,
// else the update fails with ErrConflict.
type UpdateMemo struct {
	Title         *string
	Content       *string
	Labels        *[]string
	Checklist     *bool
	Images        *[]string
	BaseUpdatedAt *time.Time
}

// mutate looks up a memo, applies fn to it and persists the store. When fn
// returns an error or the save fails, the memo is restored to its previous
// value so memory stays consistent with disk. fn must replace slice fields
// wholesale (never mutate them in place) for the rollback to be correct.
func (s *Store) mutate(id int64, fn func(m *Memo) error) (*Memo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.memos[id]
	if !ok {
		return nil, ErrNotFound
	}
	prev := *m
	if err := fn(m); err != nil {
		*m = prev
		return nil, err
	}
	if err := s.save(); err != nil {
		*m = prev
		return nil, err
	}
	return cloneMemo(m), nil
}

// Update applies the supplied non-nil fields to an existing memo and bumps
// UpdatedAt. The resulting memo must still have a title or content.
func (s *Store) Update(id int64, in UpdateMemo) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		if in.BaseUpdatedAt != nil && !m.UpdatedAt.Equal(*in.BaseUpdatedAt) {
			return ErrConflict
		}
		if in.Title != nil {
			m.Title = strings.TrimSpace(*in.Title)
		}
		if in.Content != nil {
			m.Content = strings.TrimSpace(*in.Content)
		}
		if in.Labels != nil {
			m.Labels = normalizeLabels(*in.Labels)
		}
		if in.Checklist != nil {
			m.Checklist = *in.Checklist
		}
		if in.Images != nil {
			m.Images = normalizeImages(*in.Images)
		}
		if m.Title == "" && m.Content == "" && len(m.Images) == 0 {
			return errors.New("title, content or image required")
		}
		m.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// SetPinned pins or unpins a memo. Pinning a memo un-archives it. This does not
// change UpdatedAt.
func (s *Store) SetPinned(id int64, pinned bool) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		m.Pinned = pinned
		if pinned {
			m.Archived = false
		}
		return nil
	})
}

// SetColor changes a memo's color label. Color does not change UpdatedAt.
func (s *Store) SetColor(id int64, color string) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		m.Color = color
		return nil
	})
}

// SetArchived archives or unarchives a memo. Archiving a memo unpins it. This
// does not change UpdatedAt.
func (s *Store) SetArchived(id int64, archived bool) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		m.Archived = archived
		if archived {
			m.Pinned = false
		}
		return nil
	})
}

// SetTrashed moves a memo to the trash or restores it. Trashing also unpins;
// restoring also unarchives. This does not change UpdatedAt.
func (s *Store) SetTrashed(id int64, trashed bool) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		if trashed {
			now := time.Now().UTC()
			m.Trashed = true
			m.TrashedAt = &now
			m.Pinned = false
		} else {
			m.Trashed = false
			m.TrashedAt = nil
			m.Archived = false
		}
		return nil
	})
}

// SetCompletedCollapsed toggles whether the completed items of one checklist
// section are hidden. section is the text of the section's subheading; "" is
// the leading section (a list without subheadings is exactly that section).
// Sections that share a subheading text share their state. This does not change
// UpdatedAt.
func (s *Store) SetCompletedCollapsed(id int64, section string, collapsed bool) (*Memo, error) {
	return s.mutate(id, func(m *Memo) error {
		if section == "" {
			m.CompletedCollapsed = collapsed
			return nil
		}
		// New slices, never in-place edits, so mutate's rollback stays correct.
		i := slices.Index(m.CollapsedSections, section)
		if collapsed && i < 0 {
			m.CollapsedSections = append(slices.Clone(m.CollapsedSections), section)
		} else if !collapsed && i >= 0 {
			m.CollapsedSections = slices.Delete(slices.Clone(m.CollapsedSections), i, i+1)
		}
		return nil
	})
}

// Delete permanently removes a memo.
func (s *Store) Delete(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.memos[id]
	if !ok {
		return ErrNotFound
	}
	delete(s.memos, id)

	if err := s.save(); err != nil {
		s.memos[id] = m // restore
		return err
	}
	return nil
}

// EmptyTrash permanently deletes every trashed memo and returns how many were
// removed.
func (s *Store) EmptyTrash() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := make(map[int64]*Memo)
	for id, m := range s.memos {
		if m.Trashed {
			removed[id] = m
		}
	}
	if len(removed) == 0 {
		return 0, nil
	}
	for id := range removed {
		delete(s.memos, id)
	}

	if err := s.save(); err != nil {
		for id, m := range removed { // restore
			s.memos[id] = m
		}
		return 0, err
	}
	return len(removed), nil
}

// Duplicate creates an independent copy of a memo on top of the board. The copy
// is never pinned, archived or trashed.
func (s *Store) Duplicate(id int64) (*Memo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	src, ok := s.memos[id]
	if !ok {
		return nil, ErrNotFound
	}

	now := time.Now().UTC()
	m := &Memo{
		ID:                 s.nextID,
		Title:              src.Title,
		Content:            src.Content,
		Labels:             slices.Clone(src.Labels),
		Images:             slices.Clone(src.Images),
		Color:              src.Color,
		Checklist:          src.Checklist,
		CompletedCollapsed: src.CompletedCollapsed,
		CollapsedSections:  slices.Clone(src.CollapsedSections),
		Position:           s.maxPosition() + 1,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.memos[m.ID] = m
	s.nextID++

	if err := s.save(); err != nil {
		delete(s.memos, m.ID) // roll back to stay consistent with disk
		s.nextID--
		return nil, err
	}
	return cloneMemo(m), nil
}

// boardOrder is the board's visual order within a pin group: higher position
// first, then newest first, then higher ID first.
func boardOrder(a, b *Memo) int {
	if c := cmp.Compare(b.Position, a.Position); c != 0 {
		return c
	}
	if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(b.ID, a.ID)
}

// Move reorders a memo within its group. A group is the set of active
// (non-archived, non-trashed) memos that share the moved memo's Pinned value.
// The memo is re-inserted immediately after afterID; when afterID is 0 or not in
// the group it goes to the front (top). The whole group is then renumbered top
// to bottom. This does not change UpdatedAt.
func (s *Store) Move(id, afterID int64) (*Memo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.memos[id]
	if !ok {
		return nil, ErrNotFound
	}

	// Collect the moved memo's group in current visual order.
	group := make([]*Memo, 0)
	for _, other := range s.memos {
		if !other.Archived && !other.Trashed && other.Pinned == m.Pinned {
			group = append(group, other)
		}
	}
	slices.SortFunc(group, boardOrder)

	// Snapshot positions so we can roll back on save failure. The moved memo is
	// snapshotted explicitly: it is missing from the group when it is itself
	// archived or trashed, and would otherwise roll back to position 0.
	prev := make(map[int64]float64, len(group)+1)
	prev[m.ID] = m.Position
	for _, g := range group {
		prev[g.ID] = g.Position
	}

	// Remove the moved memo, then re-insert after afterID (or at the front).
	group = slices.DeleteFunc(group, func(g *Memo) bool { return g.ID == id })
	insertAt := 0
	if afterID != 0 {
		for i, g := range group {
			if g.ID == afterID {
				insertAt = i + 1
				break
			}
		}
	}
	group = slices.Insert(group, insertAt, m)

	// Renumber top to bottom so higher positions stay on top.
	for i, g := range group {
		g.Position = float64(len(group) - i)
	}

	if err := s.save(); err != nil {
		for _, g := range group {
			g.Position = prev[g.ID] // restore
		}
		return nil, err
	}
	return cloneMemo(m), nil
}

// Get returns a single memo by ID.
func (s *Store) Get(id int64) (*Memo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m, ok := s.memos[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneMemo(m), nil
}

// Count returns the total number of memos.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.memos)
}

// ListOptions controls filtering and pagination for List.
type ListOptions struct {
	Query  string // case-insensitive substring match on title+content
	Label  string // exact (case-insensitive) label match
	View   string // "active" (default), "archived" or "trash"
	Limit  int    // 0 means no limit
	Offset int
}

// ListResult is the outcome of a List call. Total is the number of memos that
// match the filter before pagination is applied.
type ListResult struct {
	Memos []*Memo `json:"memos"`
	Total int     `json:"total"`
}

// inView reports whether m belongs to the named view. Anything that is not
// "archived" or "trash" is treated as the default "active" view.
func inView(m *Memo, view string) bool {
	switch view {
	case "archived":
		return m.Archived && !m.Trashed
	case "trash":
		return m.Trashed
	default: // "active"
		return !m.Archived && !m.Trashed
	}
}

// List returns memos matching opt, sorted pinned-first, then by descending
// position, then newest-first.
func (s *Store) List(opt ListOptions) ListResult {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := strings.ToLower(strings.TrimSpace(opt.Query))
	label := strings.ToLower(strings.TrimSpace(opt.Label))
	view := strings.TrimSpace(opt.View)

	var filtered []*Memo
	for _, m := range s.memos {
		if !inView(m, view) {
			continue
		}
		if label != "" && !hasLabel(m, label) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(m.Title+"\n"+m.Content), query) {
			continue
		}
		filtered = append(filtered, m)
	}

	slices.SortFunc(filtered, func(a, b *Memo) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1 // pinned memos first
			}
			return 1
		}
		return boardOrder(a, b)
	})

	total := len(filtered)
	start := min(max(opt.Offset, 0), total)
	end := total
	if opt.Limit > 0 && start+opt.Limit < end {
		end = start + opt.Limit
	}

	result := ListResult{Memos: make([]*Memo, 0, end-start), Total: total}
	for _, m := range filtered[start:end] {
		result.Memos = append(result.Memos, cloneMemo(m))
	}
	return result
}

// hasLabel reports whether m carries the given label (compared case-insensitively;
// want must already be lower-cased).
func hasLabel(m *Memo, want string) bool {
	for _, l := range m.Labels {
		if strings.ToLower(l) == want {
			return true
		}
	}
	return false
}

// LabelInfo is a label together with how many memos carry it.
type LabelInfo struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Labels returns every label used by a non-trashed memo, ordered by descending
// usage and then alphabetically. Labels are grouped case-insensitively, keeping
// the first casing encountered.
func (s *Store) Labels() []LabelInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]int)
	names := make(map[string]string) // lower-case key -> display name
	for _, m := range s.memos {
		if m.Trashed {
			continue
		}
		for _, l := range m.Labels {
			key := strings.ToLower(l)
			if _, ok := names[key]; !ok {
				names[key] = l
			}
			counts[key]++
		}
	}
	labels := make([]LabelInfo, 0, len(counts))
	for key, count := range counts {
		labels = append(labels, LabelInfo{Name: names[key], Count: count})
	}
	slices.SortFunc(labels, func(a, b LabelInfo) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return labels
}

// Stats returns the number of memos in each top-level bucket. notes counts
// active memos (neither archived nor trashed).
func (s *Store) Stats() (notes, archived, trashed int) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, m := range s.memos {
		switch {
		case m.Trashed:
			trashed++
		case m.Archived:
			archived++
		default:
			notes++
		}
	}
	return notes, archived, trashed
}
