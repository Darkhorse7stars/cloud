// Copyright © 2026 Hanzo AI. MIT License.

package cron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

// A backup is a cron entry whose ConfigMap says what it saves, in data.backup. It
// runs on the same schedules as every other entry; what this file adds is the
// operator's hold on it: the state, the switch, and a run now.
//
// The switch is the schedule's own pause. A paused schedule stays registered and
// reconcile keeps its pause, so a backup turned off stays off across restarts and
// edits of its ConfigMap until somebody turns it on again.

// ErrNoBackup is the answer for a name that is not a registered backup.
var ErrNoBackup = errors.New("no backup of that name is scheduled")

// Backup is one scheduled backup as an operator reads it.
type Backup struct {
	// Name is the entry's name, and how it is addressed.
	Name string `json:"name"`
	// About says what it saves.
	About string `json:"about"`
	// Schedule is its cron expression, in UTC.
	Schedule string `json:"schedule"`
	// On is false while it is switched off.
	On bool `json:"on"`
	// Next is when it runs next, RFC 3339; empty while it is off.
	Next string `json:"next,omitempty"`
	// Last is when its last run ended, RFC 3339; empty if none is on record.
	Last string `json:"last,omitempty"`
	// Result is ok or failed, of the last run.
	Result string `json:"result,omitempty"`
	// Error is why the last run failed.
	Error string `json:"error,omitempty"`
	// Running is true while a run is in progress.
	Running bool `json:"running"`
	// Stored is what its last good run reported about the copy; absent when the
	// archive has no report or cannot be read.
	Stored *Stored `json:"stored,omitempty"`
}

// Stored is the report a backup leaves on the archive after it has read its copy back.
type Stored struct {
	// At is when the copy was checked, RFC 3339.
	At string `json:"at"`
	// Bytes is the size of the copy.
	Bytes int64 `json:"bytes"`
	// SHA256 is the verified digest of the stored backup artifact, when recorded.
	SHA256 string `json:"sha256,omitempty"`
	// Note is one line about it.
	Note string `json:"note,omitempty"`
	// Free and Total are the archive drive's bytes, from the job that can see it.
	Free  int64 `json:"free,omitempty"`
	Total int64 `json:"total,omitempty"`
}

// Backups lists every registered backup, by name.
func Backups(ctx context.Context) ([]Backup, error) {
	v, err := backupView()
	if err != nil {
		return nil, err
	}
	k := activityKube()
	entries, err := k.listEnabled(ctx)
	if err != nil {
		return nil, err
	}
	runs, err := k.runs(ctx)
	if err != nil {
		return nil, err
	}
	out := []Backup{}
	for _, e := range entries {
		if e.Backup == "" {
			continue
		}
		s, ok, err := v.DescribeSchedule(namespace, idPrefix+e.Name)
		if err != nil {
			return nil, err
		}
		if !ok || s == nil {
			continue // declared, and not registered until the next reconcile
		}
		b := Backup{Name: e.Name, About: e.Backup, Schedule: e.Schedule, On: !s.State.Paused}
		if b.On {
			b.Next = s.Info.NextActionTime
		}
		var r runStatus
		if json.Unmarshal([]byte(runs[idPrefix+e.Name]), &r) == nil {
			b.Last, b.Result, b.Error = r.At, r.Result, r.Error
		}
		if e.Kind == kindTask {
			b.Running = isTaskActive(e.Name)
		} else {
			if b.Running, err = k.hasActiveJob(ctx, e.Name, ""); err != nil {
				return nil, err
			}
		}
		b.Stored = stored(ctx, e.Name)
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// SetBackup turns one backup on or off.
func SetBackup(ctx context.Context, name string, on bool, who string) error {
	v, s, err := backup(ctx, name)
	if err != nil {
		return err
	}
	if s.State.Paused == !on {
		return nil
	}
	s.State = tasksengine.ScheduleState{Paused: !on, Note: who}
	activityLog().Info("cron: backup switched", "backup", name, "on", on, "by", who)
	return v.CreateSchedule(*s)
}

// RunBackup starts one backup now, on or off. A run already in progress is left
// alone and no second one starts: runJob skips an entry whose Job is active.
func RunBackup(ctx context.Context, name, who string) error {
	v, s, err := backup(ctx, name)
	if err != nil {
		return err
	}
	activityLog().Info("cron: backup started by hand", "backup", name, "by", who)
	_, err = v.TriggerSchedule(namespace, s.ScheduleId, "")
	return err
}

func backupView() (tasksengine.View, error) {
	eng := currentEngine()
	if eng == nil {
		return tasksengine.View{}, errors.New("the task engine is not ready")
	}
	return eng.View(tasksengine.Org(org())), nil
}

// backup resolves name to its schedule, and refuses any entry that is not a backup:
// this surface switches backups, never billing or the reconcile itself.
func backup(ctx context.Context, name string) (tasksengine.View, *tasksengine.Schedule, error) {
	v, err := backupView()
	if err != nil {
		return v, nil, err
	}
	entries, err := activityKube().listEnabled(ctx)
	if err != nil {
		return v, nil, err
	}
	for _, e := range entries {
		if e.Name != name || e.Backup == "" {
			continue
		}
		s, ok, err := v.DescribeSchedule(namespace, idPrefix+name)
		if err != nil {
			return v, nil, err
		}
		if ok && s != nil {
			return v, s, nil
		}
	}
	return v, nil, ErrNoBackup
}

var statusClient = &http.Client{Timeout: 3 * time.Second}

// stored reads the report of one backup from BACKUP_STATUS_URL when set, or
// directly from the S3 backup status bucket (hanzo-backup/status/<name>.json)
// written by in-process backup tasks. No report is nil, never a zero size.
func stored(ctx context.Context, name string) *Stored {
	if base := strings.TrimRight(env.Or("BACKUP_STATUS_URL", ""), "/"); base != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s.json", base, url.PathEscape(name)), nil)
		if err == nil {
			resp, err := statusClient.Do(req)
			if err == nil {
				defer resp.Body.Close()
				var s Stored
				if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&s) == nil && s.At != "" {
					return &s
				}
			}
		}
		return nil
	}
	return readStoredStatusFromS3(ctx, name)
}
