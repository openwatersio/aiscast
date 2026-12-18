package main

import (
	"encoding/json"
	"os"
	"strings"
	"time"
)

// Ban state is saved on shutdown and once a minute when it has changed, and restored at start, so a deploy
// does not forgive every strike and penalty. A crash loses at most the last minute. The per-minute refusal
// windows are not saved: they reset within a minute anyway. The /48 widening map is rebuilt from the
// addresses under penalty.

type banStateEntry struct {
	Strikes int       `json:"strikes"`
	Last    time.Time `json:"last"`
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
	Renewed []string  `json:"renewed,omitempty"`
}

type banState struct {
	Mode     string                   `json:"mode"` // the BANS mode that saved it
	Subjects map[string]banStateEntry `json:"subjects"`
}

// save writes the table to path if it changed since the last save, or always when force is set. A subject
// whose penalty is over and whose strikes have all decayed is left out. Saves run one at a time, snapshot
// and write together, so an older snapshot never replaces a newer one. The file holds client addresses and
// token subs, so only the server's user may read it.
func (b *banTable) save(path string, force bool) error {
	b.saving.Lock()
	defer b.saving.Unlock()
	b.mu.Lock()
	if !force && b.changes == b.saved {
		b.mu.Unlock()
		return nil
	}
	now, changes := b.now(), b.changes
	st := banState{Mode: b.mode.String(), Subjects: make(map[string]banStateEntry, len(b.m))}
	for k, e := range b.m {
		if !e.penalized(now) && e.decayed(now) == 0 {
			continue
		}
		se := banStateEntry{Strikes: e.strikes, Last: e.last, Since: e.since, Until: e.until}
		if e.penalized(now) { // the neighbors who renewed matter only while the penalty runs
			for sub := range e.renewed {
				se.Renewed = append(se.Renewed, sub)
			}
		}
		st.Subjects[k] = se
	}
	b.mu.Unlock()
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// Whole or absent: a crash mid-write leaves the last save in place. The temp file is made afresh, so it
	// carries writeSynced's 0600 whatever an earlier one had.
	tmp := path + ".tmp"
	os.Remove(tmp)
	if err := writeSynced(tmp, data); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	b.mu.Lock()
	b.saved = max(b.saved, changes)
	b.mu.Unlock()
	return nil
}

// load restores a table saved by save, skipping subjects that have run their course while the server was
// down and keys it does not recognize, and returns how many it restored. Time spent down counts toward a
// penalty and toward decay. A table saved in log or off mode restores nothing into one that holds: its
// penalties were never enforced or announced, and log mode is how they are measured before anyone is held.
// An entry stamped more than a minute later than now, from a clock that ran ahead, is dropped, since its
// penalty would run past the ladder and its strikes would grow as they decay.
func (b *banTable) load(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var st banState
	if err := json.Unmarshal(data, &st); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	now := b.now()
	if b.mode == bansOn && st.Mode != bansOn.String() {
		return 0, nil
	}
	for k, se := range st.Subjects {
		if len(k) < 3 || (k[:2] != "a:" && k[:2] != "w:" && k[:2] != "t:") || len(b.m) >= banMaxSubjects {
			continue
		}
		e := &banEntry{strikes: se.Strikes, last: se.Last, since: se.Since, until: se.Until}
		if e.strikes <= 0 || e.last.After(now.Add(time.Minute)) || e.until.Sub(now) > banLadder[len(banLadder)-1] || (!e.penalized(now) && e.decayed(now) == 0) {
			continue
		}
		for _, sub := range se.Renewed {
			if len(e.renewed) >= maxRenewed {
				break
			}
			if e.renewed == nil {
				e.renewed = map[string]bool{}
			}
			e.renewed[sub] = true
		}
		b.m[k] = e
	}
	for k, e := range b.m {
		if w := wideKey(strings.TrimPrefix(k, "a:")); w != "" && strings.HasPrefix(k, "a:") && e.penalized(now) {
			if b.wide[w] == nil {
				b.wide[w] = map[string]bool{}
			}
			b.wide[w][k] = true
		}
	}
	b.n.Store(int64(len(b.m)))
	return len(b.m), nil
}
