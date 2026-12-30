package skill

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Curator maintains a store partition: auditing, deduplicating and pruning.
// Operations do direct filesystem work under the store's root lock so they
// serialize with Store writes; they never call public Store methods while
// holding that lock (it is not reentrant).
type Curator struct {
	store *Store

	// Now supplies the current time for Prune; nil means time.Now.
	Now func() time.Time
}

// NewCurator creates a curator for the store.
func NewCurator(store *Store) (*Curator, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	return &Curator{store: store}, nil
}

func (c *Curator) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// DuplicateGroup lists the directories sharing one frontmatter name.
type DuplicateGroup struct {
	Name string
	Dirs []string
}

// InvalidSkill describes a partition directory that does not parse as a skill.
type InvalidSkill struct {
	Dir    string
	Reason string
}

// AuditReport summarizes a partition's health.
type AuditReport struct {
	Skills     []Skill
	Duplicates []DuplicateGroup
	Invalid    []InvalidSkill
}

// Audit scans the partition without modifying it.
func (c *Curator) Audit(agentID string) (*AuditReport, error) {
	lk := lockForRoot(c.store.root)
	lk.Lock()
	defer lk.Unlock()

	partition, err := c.store.equip(agentID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(partition)
	if err != nil {
		if os.IsNotExist(err) {
			return &AuditReport{}, nil
		}
		return nil, fmt.Errorf("skill: read partition: %w", err)
	}

	report := &AuditReport{}
	byName := make(map[string][]string)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(partition, entry.Name())
		sk, err := parseSKILLFile(filepath.Join(dir, "SKILL.md"), dir)
		if err != nil {
			report.Invalid = append(report.Invalid, InvalidSkill{Dir: entry.Name(), Reason: err.Error()})
			continue
		}
		report.Skills = append(report.Skills, *sk)
		byName[sk.Name] = append(byName[sk.Name], entry.Name())
	}
	for name, dirs := range byName {
		if len(dirs) > 1 {
			sort.Strings(dirs)
			report.Duplicates = append(report.Duplicates, DuplicateGroup{Name: name, Dirs: dirs})
		}
	}
	sort.Slice(report.Duplicates, func(left, right int) bool {
		return report.Duplicates[left].Name < report.Duplicates[right].Name
	})
	sort.Slice(report.Skills, func(left, right int) bool {
		return report.Skills[left].Name < report.Skills[right].Name
	})
	return report, nil
}

// Dedupe removes directories sharing a frontmatter name, keeping the newest
// SKILL.md mtime; equal mtimes keep the lexicographically smaller directory
// name. It returns the removed directory basenames.
func (c *Curator) Dedupe(agentID string) ([]string, error) {
	lk := lockForRoot(c.store.root)
	lk.Lock()
	defer lk.Unlock()

	partition, err := c.store.equip(agentID)
	if err != nil {
		return nil, err
	}
	groups, err := scanSkillCandidates(partition)
	if err != nil {
		return nil, err
	}

	var removed []string
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		sort.Slice(group, func(left, right int) bool {
			if group[left].modTime.Equal(group[right].modTime) {
				return group[left].dir < group[right].dir
			}
			return group[left].modTime.After(group[right].modTime)
		})
		for _, loser := range group[1:] {
			if err := os.RemoveAll(filepath.Join(partition, loser.dir)); err != nil {
				return removed, fmt.Errorf("skill: dedupe remove %q: %w", loser.dir, err)
			}
			removed = append(removed, loser.dir)
		}
	}
	sort.Strings(removed)
	return removed, nil
}

// Prune removes skills whose SKILL.md mtime is older than maxAge and returns
// the removed directory basenames. The partition directory itself is kept (its
// existence marks the partition as equipped) and the seed is never touched.
// mtime reflects copy/equip time, not authorship.
func (c *Curator) Prune(agentID string, maxAge time.Duration) ([]string, error) {
	if maxAge <= 0 {
		return nil, fmt.Errorf("%w: maxAge must be positive", ErrInvalidInput)
	}
	lk := lockForRoot(c.store.root)
	lk.Lock()
	defer lk.Unlock()

	partition, err := c.store.equip(agentID)
	if err != nil {
		return nil, err
	}
	groups, err := scanSkillCandidates(partition)
	if err != nil {
		return nil, err
	}

	cutoff := c.now().Add(-maxAge)
	var removed []string
	for _, group := range groups {
		for _, candidate := range group {
			if !candidate.modTime.Before(cutoff) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(partition, candidate.dir)); err != nil {
				return removed, fmt.Errorf("skill: prune remove %q: %w", candidate.dir, err)
			}
			removed = append(removed, candidate.dir)
		}
	}
	sort.Strings(removed)
	return removed, nil
}

type skillCandidate struct {
	dir     string
	modTime time.Time
}

// scanSkillCandidates groups parseable skill directories by frontmatter name.
// The caller must hold the store's root lock.
func scanSkillCandidates(partition string) (map[string][]skillCandidate, error) {
	entries, err := os.ReadDir(partition)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("skill: read partition: %w", err)
	}
	groups := make(map[string][]skillCandidate)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(partition, entry.Name())
		skillPath := filepath.Join(dir, "SKILL.md")
		info, err := os.Stat(skillPath)
		if err != nil {
			continue
		}
		sk, err := parseSKILLFile(skillPath, dir)
		if err != nil {
			continue
		}
		groups[sk.Name] = append(groups[sk.Name], skillCandidate{dir: entry.Name(), modTime: info.ModTime()})
	}
	return groups, nil
}
