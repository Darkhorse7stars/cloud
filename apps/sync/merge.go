package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// merge.go joins a branch both hosts moved.
//
// [work.advance] only moves a ref forward and answers a split with a Conflict,
// so two hosts that each took a commit the other has not seen stay split: every
// later push on either side is refused the same way, and neither side's work
// reaches the other.
//
// join resolves that by ADDING a commit, never by moving a ref back. The commit
// has both tips as parents, so the destination's history stays inside it and the
// source's arrives with it, and it is pushed to the destination as an ordinary
// fast-forward — the same non-forcing push advance makes, so a destination that
// moved in the meantime refuses it and nothing is lost. The other direction then
// finds the destination ahead of its own tip and carries the join out as one more
// fast-forward.
//
// Only a join git can compute without a person is made. merge-tree answers
// without a work tree: exit 0 when the two sides touch different lines, 1 when
// they touch the same ones, and fails outright on histories with no common
// ancestor. The last two are the Conflict advance reported, still reported, with
// both ends untouched.

// joinConfig is the identity a join is committed as.
var joinConfig = []string{"user.name=Hanzo Sync", "user.email=sync@hanzo.ai"}

// join merges the source's tip into the destination's for ref, after an advance
// answered a divergence. The two tips are where advance parked them in the
// transit repository. The returned outcome is Applied when the join landed, and
// otherwise the Conflict it was given, with the reason a join was not made.
func (w *work) join(ctx context.Context, to remote, ref string, was outcome) (outcome, error) {
	dst, src := scratch("dst", ref), scratch("src", ref)

	tree, why, err := w.mergeTree(ctx, dst, src)
	if err != nil {
		return outcome{}, err
	}
	if tree == "" {
		was.Detail = ref + " has diverged and the two sides cannot be joined without a person: " + why
		return was, nil
	}

	d, err := w.oid(ctx, dst)
	if err != nil {
		return outcome{}, err
	}
	s, err := w.oid(ctx, src)
	if err != nil {
		return outcome{}, err
	}
	cmd, err := gitCmd(ctx, nil, joinConfig, "--git-dir="+w.dir, "commit-tree", tree,
		"-p", d, "-p", s, "-m", fmt.Sprintf("Join %s from the source (%.8s into %.8s)", ref, s, d))
	if err != nil {
		return outcome{}, err
	}
	var out bytes.Buffer
	stderr := &cappedBuffer{cap: stderrCap}
	cmd.Stdout, cmd.Stderr = &out, stderr
	if err := cmd.Run(); err != nil {
		return outcome{}, fmt.Errorf("commit the join of %s: %w: %s", ref, err, sanitizeGitErr(stderr.String()))
	}
	joined := strings.TrimSpace(out.String())

	rejected, err := w.push(ctx, to, joined, ref)
	switch {
	case err != nil:
		return outcome{}, err
	case rejected != "":
		// The destination moved while the join was made; the next advance sees the
		// new tip and joins against that.
		was.Detail = ref + " moved on the receiving side while it was being joined; nothing was changed"
		return was, nil
	}
	return outcome{Applied: true, Before: was.Before, After: joined,
		Detail: ref + " was joined: both sides' commits are in the result"}, nil
}

// mergeTree is the tree two local refs merge to, or "" and the reason when git
// will not merge them unattended.
func (w *work) mergeTree(ctx context.Context, a, b string) (tree, why string, err error) {
	cmd, err := gitCmd(ctx, nil, nil, "--git-dir="+w.dir, "merge-tree", "--write-tree", "--no-messages", a, b)
	if err != nil {
		return "", "", err
	}
	var out bytes.Buffer
	stderr := &cappedBuffer{cap: stderrCap}
	cmd.Stdout, cmd.Stderr = &out, stderr
	switch runErr := cmd.Run(); {
	case runErr == nil:
		return strings.TrimSpace(strings.SplitN(out.String(), "\n", 2)[0]), "", nil
	case isExit(runErr, 1):
		return "", "the same lines changed on both sides", nil
	default:
		if msg := strings.TrimSpace(sanitizeGitErr(stderr.String())); msg != "" {
			return "", msg, nil
		}
		return "", "git could not merge them", nil
	}
}

// isExit reports whether err is a process that exited with code.
func isExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}
