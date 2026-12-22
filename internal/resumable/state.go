package resumable

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// StateFilename is stored under each project's .git directory (keyed per
// worktree path so projects sharing a remote name never race).
const StateFilename = "repo-resumable.json"

// Phase constants matching the 4-phase sabr-inspired state machine.
const (
	PhaseInit    = "init"
	PhaseHistory = "history"
	PhaseBlobs   = "blobs"
	PhaseDone    = "done"
)

// State persists resumable fetch progress across drops, kills, and reboots.
type State struct {
	Remote        string `json:"remote"`
	Phase         string `json:"phase"`
	UseFilter     bool   `json:"use_filter"`
	DepthTarget   int    `json:"depth_target"` // 0 = full history
	CurrentDepth  int    `json:"current_depth"`
	HistoryStep   int    `json:"history_step"`
	BlobBatch     int    `json:"blob_batch"`
	BlobsFetched  int    `json:"blobs_fetched"`
	DropsSurvived int    `json:"drops_survived"`
	TargetOID     string `json:"target_oid,omitempty"`
}

// DefaultState returns a fresh initial State for the given remote and depth.
func DefaultState(remote string, depthTarget int, useFilter bool) *State {
	return &State{
		Remote:      remote,
		Phase:       PhaseInit,
		UseFilter:   useFilter,
		DepthTarget: depthTarget,
		HistoryStep: DefaultHistoryStep,
		BlobBatch:   DefaultBlobBatch,
	}
}

// LoadState loads an existing state file if it matches remote, or returns a
// fresh default state.
func LoadState(path, remote string, depthTarget int, useFilter bool) *State {
	data, err := os.ReadFile(path)
	if err != nil {
		return DefaultState(remote, depthTarget, useFilter)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil || st.Remote != remote {
		return DefaultState(remote, depthTarget, useFilter)
	}
	if st.Phase == "" {
		st.Phase = PhaseInit
	}
	if st.HistoryStep < MinHistoryStep {
		st.HistoryStep = DefaultHistoryStep
	}
	if st.BlobBatch < MinBlobBatch {
		st.BlobBatch = DefaultBlobBatch
	}
	return &st
}

// Save writes the state atomically using a temp file + fsync + rename.
func (s *State) Save(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, StateFilename+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// ClearState deletes the state file if present.
func ClearState(path string) {
	_ = os.Remove(path)
}
