package follow

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// inventory is collected before changing the active pointer. Only exact
// positive decimal suffixes take part in inferring intermediate rotations.
type inventory struct {
	byID       map[string]candidate
	numeric    map[int]candidate
	incomplete bool
}

func suffix(base, path string) int {
	tail, ok := strings.CutPrefix(path, base+".")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(tail)
	if err != nil || n <= 0 || strconv.Itoa(n) != tail {
		return 0
	}
	return n
}

func siblings(path string, known bool) inventory {
	v := inventory{byID: map[string]candidate{}, numeric: map[int]candidate{}}
	dir := filepath.Dir(path)
	d, err := os.Open(dir)
	if err != nil {
		v.incomplete = true
		return v
	}
	defer d.Close()
	names, err := d.Readdirnames(maxDirEntries + 1)
	if err != nil || len(names) > maxDirEntries {
		v.incomplete = true
	}
	for _, name := range names {
		p := filepath.Join(dir, name)
		if p == path {
			continue
		}
		n := suffix(path, p)
		if n == 0 && !known {
			continue
		}
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			if n != 0 {
				v.incomplete = true
			}
			continue
		}
		f, c, err := inspect(p)
		if err != nil {
			if n != 0 {
				v.incomplete = true
			}
			continue
		}
		f.Close()
		if existing, exists := v.byID[c.id]; exists && n != 0 && suffix(path, existing.path) != 0 {
			v.incomplete = true
		}
		if _, exists := v.byID[c.id]; !exists || n != 0 {
			v.byID[c.id] = c
		}
		if n != 0 {
			v.numeric[n] = c
		}
	}
	return v
}

func (m *Manager) owner(id string) string {
	for _, s := range m.sources {
		for _, g := range s.Generations {
			if g.FileID == id && g.State != "lost" {
				return s.path
			}
		}
	}
	return ""
}

func newGen(c candidate, state string) generation {
	return generation{ID: randomID(), Path: c.path, FileID: c.id, Size: c.size, State: state}
}

func (m *Manager) initial(s *source, f *os.File, c candidate) error {
	g := newGen(c, "active")
	if !m.fromStart && c.size > 0 {
		g.Offset = c.size
		g.Initial = c.size
		var last [1]byte
		if _, err := f.ReadAt(last[:], c.size-1); err != nil {
			return err
		}
		g.Skip = last[0] != '\n'
		a, err := anchor(f, c.size)
		if err != nil {
			return err
		}
		g.Anchor = a
	}
	s.Generations = []generation{g}
	m.exclude(s, siblings(s.path, false))
	return m.save(s, nil)
}

// Keep exclusions by identity even as .1 moves to .2, etc. A partial
// inventory cannot establish that a candidate was previously absent.
func (m *Manager) exclude(s *source, v inventory) {
	for _, a := range v.numeric {
		if m.owner(a.id) == "" && !slices.Contains(s.Excluded, a.id) {
			if len(s.Excluded) >= maxArchives {
				v.incomplete = true
				break
			}
			s.Excluded = append(s.Excluded, a.id)
		}
	}
	if v.incomplete {
		s.Uncertain = true
		s.report(s.Generations[0], "archive inventory incomplete, numeric inference disabled")
	}
}

// recoverBetween uses the verified former primary as the upper bound.
// A newly seen filename alone is insufficient evidence of a rotation.
func (m *Manager) recoverBetween(s *source, v inventory, current candidate) []generation {
	old := &s.Generations[0]
	old.State = "draining"
	a, found := v.byID[old.FileID]
	if found {
		f, actual, err := inspect(a.path)
		found = false
		if err == nil {
			ok, err := valid(f, *old, actual.size)
			f.Close()
			found = err == nil && ok && actual.id == old.FileID
		}
	}
	if !found {
		if m.open[old.ID] == nil {
			old.State = "missing"
			s.report(*old, "previous generation unavailable, possible offline gap")
		} else {
			s.report(*old, "previous generation only available via open handle, possible rotation gap")
		}
		return nil
	}
	old.Path = a.path
	n := suffix(s.path, a.path)
	if n <= 1 {
		return nil
	}
	if s.Uncertain || v.incomplete || n > maxArchives {
		s.report(*old, "cannot verify numeric rotation sequence")
		return nil
	}
	var inferred []generation
	seen := map[string]bool{current.id: true}
	for i := n - 1; i > 0; i-- {
		b, ok := v.numeric[i]
		switch {
		case !ok:
			s.report(*old, fmt.Sprintf("missing numeric archive .%d", i))
		case seen[b.id] || slices.Contains(s.Excluded, b.id) || m.owner(b.id) != "":
			s.report(*old, fmt.Sprintf("ambiguous or already known archive .%d skipped", i))
		case len(inferred) >= maxHistory-2:
			s.report(*old, "archive recovery limit reached")
			return inferred
		default:
			g := newGen(b, "draining")
			g.Inferred = true
			inferred = append(inferred, g)
			seen[b.id] = true
		}
	}
	return inferred
}

// rotate handles both replacement and same-object truncation. Commit old,
// inferred and active generations together, before scheduling any reads.
func (m *Manager) rotate(s *source, c candidate, rewrite bool) error {
	old := &s.Generations[0]
	v := siblings(s.path, true)
	var inferred []generation
	if rewrite {
		old.State = "lost"
		s.report(*old, "truncation or rewrite, unread bytes may be lost")
		m.closeCursor(old.ID)
	} else {
		inferred = m.recoverBetween(s, v, c)
	}
	// A path can move back to a previously followed object. Resume its
	// generation instead of starting a new copy of its committed prefix.
	active := newGen(c, "active")
	if !rewrite {
		for i, g := range s.Generations {
			if g.FileID == c.id && g.State != "lost" {
				active = g
				active.State = "active"
				active.Path = s.path
				s.Generations = slices.Delete(s.Generations, i, i+1)
				break
			}
		}
	}
	s.Generations = append(append([]generation{active}, inferred...), s.Generations...)
	for len(s.Generations) > maxHistory {
		i := len(s.Generations) - 1
		g := s.Generations[i]
		if g.State != "retired" && g.State != "lost" {
			s.report(g, "generation history limit reached")
		}
		m.closeCursor(g.ID)
		s.Generations = s.Generations[:i]
	}
	m.exclude(s, v)
	return m.save(s, nil)
}

func (m *Manager) reconcile(s *source) error {
	if m.dbPath != "" {
		if real, err := filepath.EvalSymlinks(s.path); err == nil {
			if rel, err := filepath.Rel(m.dbPath, real); err == nil && filepath.IsLocal(rel) {
				return fmt.Errorf("refusing to follow database path %s", real)
			}
		}
	}
	f, c, err := inspect(s.path)
	if err != nil {
		return err
	}
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	if other := m.owner(c.id); other != "" && other != s.path {
		return fmt.Errorf("alias of %s", other)
	}
	if len(s.Generations) == 0 {
		if err = m.initial(s, f, c); err != nil {
			return err
		}
	} else {
		prev := s.Generations[0]
		if prev.FileID != c.id {
			if err = m.rotate(s, c, false); err != nil {
				return err
			}
		} else {
			ok, err := valid(f, prev, c.size)
			if err != nil {
				return err
			}
			if !ok {
				if err = m.rotate(s, c, true); err != nil {
					return err
				}
			}
		}
	}
	g := s.Generations[0]
	if m.open[g.ID] == nil {
		if len(m.open) >= maxOpen {
			// Keep scheduling the existing drains. Blocking this entire source
			// would prevent those descriptors from ever being released.
			return nil
		}
		m.retain(g, f)
		f = nil
	}
	return nil
}
