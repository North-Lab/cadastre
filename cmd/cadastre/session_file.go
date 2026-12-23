package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// savedSession is a login on this computer, with what it takes to reach the
// node again.
type savedSession struct {
	URL               string `json:"url"`
	CACertificateFile string `json:"ca_certificate_file,omitempty"`
	Value             string `json:"value"`
}

var errNotLoggedIn = errors.New("you are not logged in; run cadastre login")

func sessionFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "cadastre", "session.json"), nil
}

func loadSession() (savedSession, error) {
	var saved savedSession
	file, err := sessionFile()
	if err != nil {
		return saved, err
	}
	content, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return saved, errNotLoggedIn
	}
	if err != nil {
		return saved, err
	}
	if err := json.Unmarshal(content, &saved); err != nil {
		return saved, fmt.Errorf("%s cannot be read; run cadastre login to replace it: %w", file, err)
	}
	return saved, nil
}

// save writes a new file and moves it into place, so that the session is never
// in a file that other users of the computer can read.
func (s savedSession) save() error {
	file, err := sessionFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	content, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// CreateTemp gives the file the mode 0600.
	replacement, err := os.CreateTemp(filepath.Dir(file), "session-*")
	if err != nil {
		return err
	}
	_, err = replacement.Write(append(content, '\n'))
	err = errors.Join(err, replacement.Close())
	if err == nil {
		err = os.Rename(replacement.Name(), file)
	}
	if err != nil {
		os.Remove(replacement.Name())
	}
	return err
}

func forgetSession() error {
	file, err := sessionFile()
	if err != nil {
		return err
	}
	return os.Remove(file)
}
