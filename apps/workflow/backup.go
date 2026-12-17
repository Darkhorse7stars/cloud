// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"context"
	"errors"
	"net/http"

	"hanzo.ai/cloud/cron"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// The scheduled backups, for admin.hanzo.ai. They are schedules of this engine in the
// platform's own org, so the org-scoped workflow surface would show them to that org's
// members and to nobody else. These ops are a SuperAdmin's alone: the group refuses on
// the routed path and each op asks again, because MCP and the call plane invoke an op
// with no route in front of it.
func useBackups(app cloud.Router) {
	g := app.Group("/v1/admin/backup", cloud.Gate(cloud.Super))
	g.Use(cloud.Bridge())
	g.Get("", listBackups)
	g.Put("/:name", switchBackup)
	g.Post("/:name/run", runBackup, zip.WithStatus(http.StatusAccepted))
}

type backupsIn struct{}

// backupList is every scheduled backup.
type backupList struct {
	// Backups holds one row per scheduled backup, by name.
	Backups []cron.Backup `json:"backups"`
}

// backupSwitch turns one backup on or off.
type backupSwitch struct {
	// Name is the backup, from the path.
	Name string `json:"name"`
	// On is the state to leave it in.
	On *bool `json:"on"`
}

// backupRef names one backup by the path.
type backupRef struct {
	// Name is the backup, from the path.
	Name string `json:"name"`
}

// backupDone is the answer to a change that was accepted.
type backupDone struct {
	// Name is the backup it was made to.
	Name string `json:"name"`
}

// Lists the scheduled backups: what each saves, whether it is on, its last run and
// the size of the copy it last checked. A SuperAdmin's alone.
func listBackups(ctx context.Context, _ *backupsIn) (*backupList, error) {
	if !principal.SuperFrom(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin required")
	}
	rows, err := cron.Backups(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "backups: %s", err)
	}
	return &backupList{Backups: rows}, nil
}

// Turns one backup on or off. Off holds across restarts until it is turned on again;
// a run in progress finishes. A SuperAdmin's alone.
func switchBackup(ctx context.Context, in *backupSwitch) (*backupDone, error) {
	if !principal.SuperFrom(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin required")
	}
	if in.On == nil {
		return nil, zip.ErrBadRequest("backup: on is required, true or false")
	}
	return backupAnswer(in.Name, cron.SetBackup(ctx, in.Name, *in.On, cloud.Who(ctx).User))
}

// Starts one backup now, whether it is on or off. While one is already running no
// second one starts. A SuperAdmin's alone.
func runBackup(ctx context.Context, in *backupRef) (*backupDone, error) {
	if !principal.SuperFrom(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin required")
	}
	return backupAnswer(in.Name, cron.RunBackup(ctx, in.Name, cloud.Who(ctx).User))
}

func backupAnswer(name string, err error) (*backupDone, error) {
	switch {
	case errors.Is(err, cron.ErrNoBackup):
		return nil, zip.ErrNotFound("backup: " + err.Error())
	case err != nil:
		return nil, zip.Errorf(http.StatusServiceUnavailable, "backup: %s", err)
	}
	return &backupDone{Name: name}, nil
}
