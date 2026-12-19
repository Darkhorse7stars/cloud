// Copyright © 2026 Hanzo AI. MIT License.

package task

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const taskStoreEnv = "CLOUD_TASK_STORE"

// localTaskEnabled reports whether task serves boards and issues from its
// embedded tracker Store instead of proxying an external forge. Disabled in
// production so prod always treats the forge as the single source of truth.
func localTaskEnabled() bool {
	if object.Production() {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(env.Or(taskStoreEnv, "")), "local")
}

func mintID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func boardFromProject(p Project) boardView {
	return boardView{
		ID:          p.ID,
		Org:         p.Org,
		Key:         p.Key,
		Name:        p.Name,
		Description: p.Description,
		CreatedAt:   p.CreatedAt,
		UpdatedAt:   p.UpdatedAt,
	}
}

func viewFromIssue(key string, i Issue) issueView {
	return issueView{
		ID:          i.ID,
		Identifier:  fmt.Sprintf("%s#%d", key, i.Number),
		ProjectKey:  key,
		Number:      i.Number,
		Kind:        i.Kind,
		Source:      i.Source,
		Repo:        i.Repo,
		ExtRef:      i.ExtRef,
		Title:       i.Title,
		Description: i.Description,
		Status:      i.Status,
		Priority:    i.Priority,
		Assignee:    i.Assignee,
	}
}

func (o ops) localStore(ctx context.Context) (*Store, string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, "", err
	}
	project := principal.ProjectFrom(ctx)
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, "", zip.Errorf(http.StatusInternalServerError, "task local store: %v", err)
	}
	return st, org, nil
}

func (o ops) localCreateProject(c *zip.Ctx) error {
	ctx := c.Context()
	st, org, err := o.localStore(ctx)
	if err != nil {
		return err
	}
	var body struct {
		Key         string `json:"key"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return zip.ErrBadRequest("invalid JSON body")
	}
	key := strings.ToUpper(strings.TrimSpace(body.Key))
	if !keyRE.MatchString(key) {
		return zip.ErrBadRequest("key must match ^[A-Z][A-Z0-9]{1,7}$")
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = key
	}
	now := time.Now().Unix()
	p := Project{
		ID:          mintID("prj_"),
		Org:         org,
		Key:         key,
		Name:        name,
		Description: strings.TrimSpace(body.Description),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := st.CreateProject(ctx, p); err != nil {
		if errors.Is(err, errConflict) {
			return zip.ErrConflict("project already exists")
		}
		return zip.Errorf(http.StatusInternalServerError, "create project: %v", err)
	}
	return c.JSON(http.StatusCreated, boardFromProject(p))
}

func (o ops) localListProjects(ctx context.Context) (*boardList, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	ps, err := st.ListProjects(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list projects: %v", err)
	}
	out := make(boardList, 0, len(ps))
	for _, p := range ps {
		out = append(out, boardFromProject(p))
	}
	return &out, nil
}

func (o ops) localGetProject(ctx context.Context, in *projectRef) (*boardView, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.ToUpper(strings.TrimSpace(in.Key))
	p, err := st.GetProject(ctx, org, key)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("project not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get project: %v", err)
	}
	v := boardFromProject(p)
	return &v, nil
}

func (o ops) localListIssues(ctx context.Context, in *issueQuery) (*issueList, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	var projectID string
	keyMap := map[string]string{}
	ps, err := st.ListProjects(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list projects: %v", err)
	}
	for _, p := range ps {
		keyMap[p.ID] = p.Key
		if in.Key != "" && strings.EqualFold(p.Key, strings.TrimSpace(in.Key)) {
			projectID = p.ID
		}
	}
	if in.Key != "" && projectID == "" {
		return nil, zip.ErrNotFound("project not found")
	}
	rows, err := st.ListIssues(ctx, org, projectID, IssueFilter{
		Status:    in.Status,
		Kind:      in.Kind,
		Repo:      in.Repo,
		Source:    in.Source,
		Scheduled: in.Scheduled,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list issues: %v", err)
	}
	out := make(issueList, 0, len(rows))
	for _, r := range rows {
		out = append(out, viewFromIssue(keyMap[r.ProjectID], r))
	}
	return &out, nil
}

func (o ops) localCreateIssue(ctx context.Context, in *newIssue) (*issueView, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	key := strings.ToUpper(strings.TrimSpace(in.Key))
	p, err := st.GetProject(ctx, org, key)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("project not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get project: %v", err)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "backlog"
	}
	if !statuses[status] {
		return nil, zip.ErrBadRequest("invalid status")
	}
	priority := strings.TrimSpace(in.Priority)
	if priority == "" {
		priority = "none"
	}
	if !priorities[priority] {
		return nil, zip.ErrBadRequest("invalid priority")
	}
	now := time.Now().Unix()
	created, err := st.CreateIssue(ctx, Issue{
		ID:          mintID("issue_"),
		ProjectID:   p.ID,
		Org:         org,
		Kind:        "issue",
		Source:      "team",
		Title:       title,
		Description: strings.TrimSpace(in.Description),
		Status:      status,
		Priority:    priority,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create issue: %v", err)
	}
	v := viewFromIssue(p.Key, created)
	return &v, nil
}

func (o ops) localGetIssue(ctx context.Context, in *issueRef) (*issueView, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.ToUpper(strings.TrimSpace(in.Key))
	p, err := st.GetProject(ctx, org, key)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("project not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get project: %v", err)
	}
	row, err := st.GetIssue(ctx, org, p.ID, int(in.Num))
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("issue not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get issue: %v", err)
	}
	v := viewFromIssue(p.Key, row)
	return &v, nil
}

func (o ops) localPatchIssue(ctx context.Context, in *issueEdit) (*issueView, error) {
	st, org, err := o.localStore(ctx)
	if err != nil {
		return nil, err
	}
	key := strings.ToUpper(strings.TrimSpace(in.Key))
	p, err := st.GetProject(ctx, org, key)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("project not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get project: %v", err)
	}
	row, err := st.GetIssue(ctx, org, p.ID, int(in.Num))
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, zip.ErrNotFound("issue not found")
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "get issue: %v", err)
	}
	if t := strings.TrimSpace(in.Title); t != "" {
		row.Title = t
	}
	if in.Description != "" {
		row.Description = strings.TrimSpace(in.Description)
	}
	if stName := strings.TrimSpace(in.Status); stName != "" {
		if !statuses[stName] {
			return nil, zip.ErrBadRequest("invalid status")
		}
		row.Status = stName
	}
	if pr := strings.TrimSpace(in.Priority); pr != "" {
		if !priorities[pr] {
			return nil, zip.ErrBadRequest("invalid priority")
		}
		row.Priority = pr
	}
	row.UpdatedAt = time.Now().Unix()
	if err := st.UpdateIssue(ctx, row); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "update issue: %v", err)
	}
	v := viewFromIssue(p.Key, row)
	return &v, nil
}
