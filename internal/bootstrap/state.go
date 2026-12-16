// Package bootstrap implements fail-closed remote-state routing. It does not
// own bootstrap/import deletion or distributed locking.
package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"freshrss-litestream-pass/internal/config"
	"freshrss-litestream-pass/internal/storage"
)

var ErrConflict = errors.New("remote or local state conflict; preserve evidence")
var ErrIntegrationPending = errors.New("TODO: FreshRSS image integration not yet configured; maintenance required")

type Marker struct {
	FormatVersion   int       `json:"format_version"`
	InstanceID      string    `json:"instance_id"`
	InitializedAt   time.Time `json:"initialized_at"`
	User            string    `json:"user"`
	FreshRSSVersion string    `json:"freshrss_version"`
	Prefix          string    `json:"prefix"`
	ReplicaPath     string    `json:"replica_path"`
}
type State struct {
	Marker                      *Marker
	Bootstrap, Backups, Replica bool
}
type Action string

const (
	Restore Action = "restore"
	Migrate Action = "migrate"
	Install Action = "install"
)

func Inspect(ctx context.Context, s storage.Store, prefix string) (State, error) {
	var st State
	keys, err := s.List(ctx, "")
	if err != nil {
		return st, err
	}
	marker := false
	for _, k := range keys {
		switch {
		case k == "initialized.json":
			marker = true
		case strings.HasPrefix(k, "bootstrap/") && !strings.HasSuffix(k, "/"):
			st.Bootstrap = true
		case strings.HasPrefix(k, "backups/") && !strings.HasSuffix(k, "/"):
			st.Backups = true
		case strings.HasPrefix(k, "litestream/") && !strings.HasSuffix(k, "/"):
			st.Replica = true
		}
	}
	if marker {
		b, e := s.Get(ctx, "initialized.json", 1<<20)
		if e != nil {
			return st, e
		}
		var m Marker
		if json.Unmarshal(b, &m) != nil || m.FormatVersion != 1 || m.InstanceID == "" || m.InitializedAt.IsZero() || m.FreshRSSVersion == "" || !config.SafePath(m.User) || strings.Contains(m.User, "/") || m.User == "_" || m.Prefix != prefix || m.ReplicaPath != "litestream" {
			return st, ErrConflict
		}
		st.Marker = &m
	}
	if st.Marker != nil && (!st.Backups || !st.Replica) || st.Marker == nil && (st.Backups || st.Replica) {
		return st, ErrConflict
	}
	return st, nil
}
func Decide(mode string, st State) (Action, error) {
	if st.Marker != nil {
		if !st.Backups || !st.Replica {
			return "", ErrConflict
		}
		return Restore, nil
	}
	if st.Backups || st.Replica {
		return "", ErrConflict
	}
	switch mode {
	case "restore":
		return "", fmt.Errorf("formal backup missing; restore never installs or falls back to bootstrap")
	case "migrate":
		if st.Bootstrap {
			return Migrate, nil
		}
		return "", fmt.Errorf("bootstrap source missing")
	case "install":
		if st.Bootstrap {
			return "", ErrConflict
		}
		return Install, nil
	default:
		return "", fmt.Errorf("invalid initialization mode")
	}
}

type Hooks struct {
	Restore func(context.Context, Marker) error
	Migrate func(context.Context) error
	Install func(context.Context) error
}

func Route(ctx context.Context, mode string, st State, h Hooks) error {
	action, err := Decide(mode, st)
	if err != nil {
		return err
	}
	switch action {
	case Restore:
		if h.Restore != nil {
			return h.Restore(ctx, *st.Marker)
		}
	case Migrate:
		if h.Migrate != nil {
			return h.Migrate(ctx)
		}
	case Install:
		if h.Install != nil {
			return h.Install(ctx)
		}
	}
	// TODO: wire pinned FreshRSS entrypoint, PHP configuration inspection,
	// read-only SQLite integrity/table checks, staging activation, BASE_URL and
	// extension imports. Do not synthesize success or write initialized.json here.
	return ErrIntegrationPending
}

// Retry retries read/restore work only. Initialization writes must track their
// own completed steps and must NOT be wrapped in this generic retry loop.
func Retry(ctx context.Context, retries int, delay time.Duration, fn func(context.Context) error) error {
	for attempt := 0; ; attempt++ {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrIntegrationPending) || attempt >= retries {
			return err
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		if delay < time.Duration(1<<62) {
			delay *= 2
		}
	}
}

// CommitMarker is deliberately only callable after an explicit readback
// verifier, and uses conditional creation: an existing marker is never replaced.
func CommitMarker(ctx context.Context, s storage.Store, m Marker, verify func(context.Context) error) error {
	if verify == nil {
		return fmt.Errorf("readback verifier required")
	}
	if m.FormatVersion != 1 || m.InstanceID == "" || m.InitializedAt.IsZero() || !config.SafePath(m.Prefix) || !config.SafePath(m.User) || strings.Contains(m.User, "/") || m.User == "_" || m.FreshRSSVersion == "" || m.ReplicaPath != "litestream" {
		return ErrConflict
	}
	if err := verify(ctx); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := s.Create(ctx, "initialized.json", b); err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			return ErrConflict
		}
		return err
	}
	readback, err := s.Get(ctx, "initialized.json", 1<<20)
	if err != nil {
		return err
	}
	if !bytes.Equal(readback, b) {
		return ErrConflict
	}
	return nil
}
