package memory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/corningma/agent-loop/core"
	"github.com/corningma/agent-loop/model"
)

// Snapshot is the restorable state of one run.
type Snapshot struct {
	Version   int             `json:"version"`
	RunID     string          `json:"runId"`
	AgentID   string          `json:"agentId"`
	FlowName  string          `json:"flowName,omitempty"`
	Status    string          `json:"status"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
	Messages  []model.Message `json:"messages"`
	Turns     int             `json:"turns"`
	Usage     model.Usage     `json:"usage"`
	CostUSD   float64         `json:"costUsd"`
	State     map[string]any  `json:"state,omitempty"`
	Cursor    *Cursor         `json:"cursor,omitempty"`
	Result    any             `json:"result,omitempty"`
	Error     *SnapshotError  `json:"error,omitempty"`
	Meta      map[string]any  `json:"meta,omitempty"`
}

// Cursor records flow progress for resumption.
type Cursor struct {
	NodeID string `json:"nodeId"`
	// Next is the successor the executor was about to run. Without it a resume
	// can only re-execute NodeID, which is wrong for non-idempotent nodes
	// (a tool call that sends an email would fire twice).
	Next    string         `json:"next,omitempty"`
	Visits  map[string]int `json:"visits"`
	Outputs map[string]any `json:"outputs"`
}

// SnapshotError is the serialised failure of a run.
type SnapshotError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// RunStore persists run snapshots.
type RunStore interface {
	Load(runID string) (*Snapshot, error)
	Save(snapshot *Snapshot) error
	List() ([]string, error)
	Delete(runID string) error
}

// MemoryStore keeps snapshots in memory (tests, evals, ephemeral servers).
type MemoryStore struct {
	mu   sync.RWMutex
	data map[string]*Snapshot
}

// NewMemoryStore builds an in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{data: map[string]*Snapshot{}}
}

func (s *MemoryStore) Load(runID string) (*Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap, ok := s.data[runID]
	if !ok {
		return nil, nil
	}
	clone := *snap
	clone.Messages = append([]model.Message{}, snap.Messages...)
	return &clone, nil
}

func (s *MemoryStore) Save(snapshot *Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	clone := *snapshot
	clone.Messages = append([]model.Message{}, snapshot.Messages...)
	s.data[snapshot.RunID] = &clone
	return nil
}

func (s *MemoryStore) List() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.data))
	for k := range s.data {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func (s *MemoryStore) Delete(runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, runID)
	return nil
}

// FileStore writes one JSON file per run with atomic renames.
type FileStore struct{ dir string }

// NewFileStore creates the directory and returns the store.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		dir = ".agent-loop/runs"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "create run store dir %s", dir)
	}
	return &FileStore{dir: dir}, nil
}

func (s *FileStore) path(runID string) (string, error) {
	if runID == "" {
		return "", core.NewError(core.CodeCheckpointInvalid, "empty run id")
	}
	for _, r := range runID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return "", core.NewError(core.CodeCheckpointInvalid, "unsafe run id %q", runID)
		}
	}
	return filepath.Join(s.dir, runID+".json"), nil
}

func (s *FileStore) Load(runID string) (*Snapshot, error) {
	path, err := s.path(runID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, core.Wrap(core.CodeCheckpointInvalid, err, "read snapshot %s", runID)
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, core.Wrap(core.CodeCheckpointInvalid, err, "decode snapshot %s", runID)
	}
	return &snap, nil
}

func (s *FileStore) Save(snapshot *Snapshot) error {
	path, err := s.path(snapshot.RunID)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return core.Wrap(core.CodeInternal, err, "encode snapshot")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return core.Wrap(core.CodeCheckpointInvalid, err, "write snapshot tmp")
	}
	if err := os.Rename(tmp, path); err != nil {
		return core.Wrap(core.CodeCheckpointInvalid, err, "commit snapshot")
	}
	return nil
}

func (s *FileStore) List() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, core.Wrap(core.CodeCheckpointInvalid, err, "list snapshots")
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		out = append(out, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(out)
	return out, nil
}

func (s *FileStore) Delete(runID string) error {
	path, err := s.path(runID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return core.Wrap(core.CodeCheckpointInvalid, err, "delete snapshot")
	}
	return nil
}

// LongTermEntry is one durable note.
type LongTermEntry struct {
	ID        string         `json:"id"`
	Text      string         `json:"text"`
	Tags      []string       `json:"tags"`
	CreatedAt string         `json:"createdAt"`
	Seq       int            `json:"seq"`
	Meta      map[string]any `json:"meta,omitempty"`
}

// LongTermStore keeps facts reusable across runs.
type LongTermStore interface {
	Add(entry LongTermEntry) (LongTermEntry, error)
	Search(query string, limit int) ([]LongTermEntry, error)
	All() ([]LongTermEntry, error)
	Clear() error
}

// FileLongTerm is a JSONL-backed long-term store with lexical scoring.
type FileLongTerm struct {
	mu      sync.Mutex
	dir     string
	file    string
	max     int
	entries []LongTermEntry
	seq     int
	loaded  bool
}

// NewFileLongTerm creates the store.
func NewFileLongTerm(dir string, maxEntries int) (*FileLongTerm, error) {
	if dir == "" {
		dir = ".agent-loop/memory"
	}
	if maxEntries <= 0 {
		maxEntries = 500
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, core.Wrap(core.CodeConfigInvalid, err, "create memory dir %s", dir)
	}
	return &FileLongTerm{dir: dir, file: "memory.jsonl", max: maxEntries}, nil
}

func (s *FileLongTerm) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	data, err := os.ReadFile(filepath.Join(s.dir, s.file))
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e LongTermEntry
		if err := json.Unmarshal([]byte(line), &e); err == nil {
			s.entries = append(s.entries, e)
			if e.Seq > s.seq {
				s.seq = e.Seq
			}
		}
	}
}

func (s *FileLongTerm) persist() error {
	var b strings.Builder
	for _, e := range s.entries {
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(s.dir, s.file), []byte(b.String()), 0o644); err != nil {
		return core.Wrap(core.CodeInternal, err, "persist long-term memory")
	}
	return nil
}

// Add stores one entry.
func (s *FileLongTerm) Add(entry LongTermEntry) (LongTermEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()

	s.seq++
	entry.Seq = s.seq
	if entry.CreatedAt == "" {
		entry.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if entry.ID == "" {
		entry.ID = core.NewID("mem")
	}
	s.entries = append(s.entries, entry)
	if len(s.entries) > s.max {
		s.entries = s.entries[len(s.entries)-s.max:]
	}
	return entry, s.persist()
}

// Search scores entries by term overlap and tag hits.
func (s *FileLongTerm) Search(query string, limit int) ([]LongTermEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()

	if limit <= 0 {
		limit = 5
	}
	terms := tokenise(query)
	if len(terms) == 0 {
		out := append([]LongTermEntry{}, s.entries...)
		reverse(out)
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}

	type scored struct {
		entry LongTermEntry
		score int
	}
	var results []scored
	for _, e := range s.entries {
		haystack := strings.ToLower(e.Text + " " + strings.Join(e.Tags, " "))
		score := 0
		for _, t := range terms {
			if strings.Contains(haystack, t) {
				score++
			}
			for _, tag := range e.Tags {
				if strings.EqualFold(tag, t) {
					score += 2
				}
			}
		}
		if score > 0 {
			results = append(results, scored{e, score})
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].entry.Seq > results[j].entry.Seq
	})
	if len(results) > limit {
		results = results[:limit]
	}
	out := make([]LongTermEntry, len(results))
	for i, r := range results {
		out[i] = r.entry
	}
	return out, nil
}

// All returns every entry.
func (s *FileLongTerm) All() ([]LongTermEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	return append([]LongTermEntry{}, s.entries...), nil
}

// Clear removes all entries.
func (s *FileLongTerm) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = nil
	s.loaded = true
	return s.persist()
}

func tokenise(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r < 128
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) > 2 {
			out = append(out, f)
		}
	}
	return out
}

func reverse(entries []LongTermEntry) {
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
}
