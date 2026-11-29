package platform

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// An intent is durable before start_session so a lost reply can be replayed
// with the same first message and request ID. The grant never goes on disk.
// Once a turn is known, only its routing information is needed.
type record struct {
	Task          string   `json:"task"`
	Organization  string   `json:"organization"`
	RequestID     string   `json:"requestId"`
	Agent         string   `json:"agent"`
	Workspace     string   `json:"workspace"`
	Message       string   `json:"message,omitempty"`
	Turn          *turnRef `json:"turn,omitempty"`
	ReplayBlocked bool     `json:"replayBlocked,omitempty"`
	Ended         bool     `json:"ended,omitempty"`
}

type turnRef struct {
	Tenant  string `json:"tenant"`
	Session string `json:"session"`
	Context string `json:"context"`
	ID      string `json:"id"`
}

func (e *Executor) path(task string) string {
	return filepath.Join(e.config.StateDir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(task))))
}

func (e *Executor) load(task string) (record, error) {
	var r record
	data, err := os.ReadFile(e.path(task)) // #nosec G304 -- fixed-length hashed name in runner-owned directory.
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("read platform session record: %w", err)
	}
	if r.Task != task || r.Organization != e.config.Organization || r.RequestID == "" || r.Agent == "" {
		return r, errors.New("invalid platform session record")
	}
	if r.Turn == nil && e.config.GitAccess.Authenticated() && r.Workspace == "" {
		return r, errors.New("missing workspace for pending platform start with git access write")
	}
	if r.Turn == nil && r.Message == "" || r.Turn != nil && (r.Turn.ID == "" || r.Turn.Tenant == "" || r.Turn.Session == "" || r.Turn.Context == "") {
		return r, errors.New("incomplete platform session record")
	}
	return r, nil
}

func (e *Executor) save(r record) error {
	f, err := os.CreateTemp(e.config.StateDir, ".session-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(r)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := os.Rename(f.Name(), e.path(r.Task)); err != nil {
		return err
	}
	d, err := os.Open(e.config.StateDir) // #nosec G304 -- configured runner state directory.
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// Pending lists durable attempts at runner startup. Resume each task that the
// runner still owns. A crash during delivery may replay its terminal report.
func (e *Executor) Pending() ([]string, error) {
	files, err := os.ReadDir(e.config.StateDir)
	if err != nil {
		return nil, err
	}
	var tasks []string
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(e.config.StateDir, f.Name())) // #nosec G304 -- entry from runner state directory.
		if errors.Is(err, os.ErrNotExist) {
			continue
		} // Concurrent terminal delivery retired it.
		if err != nil {
			return nil, err
		}
		var r record
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		if r.Organization != e.config.Organization || filepath.Base(e.path(r.Task)) != f.Name() {
			return nil, errors.New("platform session record belongs to another task or organization")
		}
		if !r.ReplayBlocked {
			tasks = append(tasks, r.Task)
		}
	}
	return tasks, nil
}
