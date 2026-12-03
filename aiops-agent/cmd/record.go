package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// recordFile is the file diagnoses are appended to in the output directory,
// one JSON object per line, until the framework's incident archive takes
// them.
const recordFile = "incidents.jsonl"

// recorder appends records to the output directory's record file.
type recorder struct {
	f    *os.File
	path string
	n    int
}

// openRecorder opens the record file for appending, creating the directory
// and the file when they do not exist.
func openRecorder(dir string) (*recorder, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create the output directory: %w", err)
	}
	path := filepath.Join(dir, recordFile)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return nil, fmt.Errorf("failed to open the record file: %w", err)
	}
	return &recorder{f: f, path: path}, nil
}

// write appends one record as a line.
func (r *recorder) write(rec record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("failed to encode the record: %w", err)
	}
	if _, err := r.f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("failed to write %s: %w", r.path, err)
	}
	r.n++
	return nil
}

// close closes the record file. The records count as stored only once it
// returns nil.
func (r *recorder) close() error {
	if err := r.f.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", r.path, err)
	}
	return nil
}
