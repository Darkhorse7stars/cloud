package forge

import (
	"testing"
	"time"
)

// run is one run on the commit and its jobs as (name, status, conclusion).
type verdictRun struct {
	Run
	jobs [][3]string
}

func verdictOf(runs ...verdictRun) string {
	rs := make([]Run, len(runs))
	js := make([][]Job, len(runs))
	for i, r := range runs {
		rs[i] = r.Run
		for _, j := range r.jobs {
			js[i] = append(js[i], Job{Name: j[0], Status: j[1], Conclusion: j[2]})
		}
	}
	return Verdict(rs, js)
}

func cicdRun(status, conclusion string, jobs ...[3]string) verdictRun {
	return verdictRun{Run{ID: 811, Number: 411, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Status: status, Conclusion: conclusion}, jobs}
}

// One word answers "is this commit green?". Failure outranks everything, a run
// still going outranks one waiting, and green is only ever every job success or
// skipped; a commit nothing ran on is none, not passed.
func TestVerdictIsOneWordForTheWholeCommit(t *testing.T) {
	for _, c := range []struct {
		name string
		runs []verdictRun
		want string
	}{
		{"no runs", nil, None},
		{"queued for a runner", []verdictRun{cicdRun("queued", "", [3]string{"image", "queued", ""})}, Queued},
		{"a job blocked while the run goes on", []verdictRun{cicdRun("in_progress", "", [3]string{"test", "completed", "success"}, [3]string{"image", "waiting", ""})}, Running},
		{"waiting only", []verdictRun{cicdRun("waiting", "", [3]string{"image", "waiting", ""})}, Queued},
		{"failed", []verdictRun{cicdRun("completed", "failure", [3]string{"test", "completed", "success"}, [3]string{"image", "completed", "failure"})}, Failed},
		{"cancelled", []verdictRun{cicdRun("completed", "cancelled", [3]string{"image", "completed", "cancelled"})}, Failed},
		{"a failed job under a run still going", []verdictRun{cicdRun("in_progress", "", [3]string{"test", "completed", "failure"}, [3]string{"image", "in_progress", ""})}, Failed},
		{"passed", []verdictRun{cicdRun("completed", "success", [3]string{"test", "completed", "success"}, [3]string{"release", "completed", "skipped"})}, Passed},
		{"completed with no conclusion is not green", []verdictRun{cicdRun("completed", "")}, Failed},
		{"another workflow failing", []verdictRun{
			cicdRun("completed", "success", [3]string{"test", "completed", "success"}),
			{Run{ID: 810, Number: 410, Attempt: 1, Workflow: "docs.yml", Ref: "main", Status: "completed", Conclusion: "failure"}, nil},
		}, Failed},
	} {
		if got := verdictOf(c.runs...); got != c.want {
			t.Errorf("%s: verdict = %q, want %q", c.name, got, c.want)
		}
	}
}

// A re-run supersedes the attempt before it, in whichever order the forge
// lists them; and a tag and the branch it was cut from are judged apart.
func TestVerdictReadsTheLatestAttemptOfEachRef(t *testing.T) {
	bad := verdictRun{Run{ID: 810, Number: 410, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Status: "completed", Conclusion: "failure"}, [][3]string{{"image", "completed", "failure"}}}
	good := verdictRun{Run{ID: 812, Number: 412, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Status: "completed", Conclusion: "success"}, [][3]string{{"image", "completed", "success"}}}
	again := bad
	again.ID, again.Attempt, again.Conclusion, again.jobs = 811, 2, "success", good.jobs
	for _, newer := range []verdictRun{good, again} {
		if got := verdictOf(newer, bad); got != Passed {
			t.Errorf("a re-run %+v: verdict = %q, want passed", newer.Run, got)
		}
		if got := verdictOf(bad, newer); got != Passed {
			t.Errorf("a re-run listed oldest first: verdict = %q, want passed", got)
		}
	}
	tag := verdictRun{Run{ID: 813, Number: 413, Attempt: 1, Workflow: "cicd.yml", Ref: "v1.2.3", Status: "completed", Conclusion: "failure"}, nil}
	if got := verdictOf(good, tag); got != Failed {
		t.Fatalf("a green branch hid a failed tag run: %q", got)
	}
	// A pull request's later green run on the branch does not hide the push run
	// that failed on it.
	push := verdictRun{Run{ID: 820, Number: 10, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "failure"}, nil}
	pr := verdictRun{Run{ID: 821, Number: 11, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "pull_request", Status: "completed", Conclusion: "success"}, nil}
	if got := verdictOf(pr, push); got != Failed {
		t.Fatalf("a green pull request hid a failed push: %q", got)
	}
	if got := Counted([]Run{pr.Run, push.Run, bad.Run, good.Run}); len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 3 {
		t.Fatalf("counted = %v, want each (workflow, ref, event) once, its latest run, in first-seen order", got)
	}
}

// A superseded run is judged by the jobs that ran and did not pass. The forge
// marks a run superseded only when it cancelled a job no runner had taken, so
// what ran green proves nothing: a superseded run can fail the commit or hold it
// running, never pass it. Its own cancelled conclusion and the jobs it cancelled
// unrun say nothing; a job that ran and failed, or that a runner held when it
// was cancelled, fails the commit. A run not superseded is judged whole, its
// cancel a failure.
func TestASupersededRunIsJudgedByTheJobsThatRan(t *testing.T) {
	ran := func(name, conclusion string) Job {
		return Job{Name: name, Status: "completed", Conclusion: conclusion, Steps: []Step{{Number: 1, Name: "run", Status: "completed", Conclusion: conclusion}}}
	}
	unrun := Job{Name: "image", Status: "completed", Conclusion: "cancelled"}
	caller := Job{Name: "release", Status: "completed", Conclusion: "cancelled"}
	superseded := Run{ID: 811, Number: 411, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "cancelled", SupersededBy: 812}
	for _, c := range []struct {
		name string
		jobs []Job
		want string
	}{
		{"a job that ran and failed", []Job{ran("test", "failure"), unrun}, Failed},
		{"a job cancelled while a runner held it", []Job{ran("test", "cancelled"), unrun}, Failed},
		{"a job that failed under a reusable caller", []Job{caller, ran("release / build", "failure"), unrun}, Failed},
		{"every job that ran passed is no proof", []Job{ran("build", "success"), unrun}, None},
		{"a reusable caller cancelled through a job it called", []Job{caller, ran("release / build", "success"), unrun}, None},
		{"nothing ran", []Job{unrun}, None},
		{"a job still running", []Job{{Name: "test", Status: "in_progress", Steps: []Step{{Number: 1}}}, unrun}, Running},
	} {
		if got := Verdict([]Run{superseded}, [][]Job{c.jobs}); got != c.want {
			t.Errorf("superseded, %s: verdict = %q, want %q", c.name, got, c.want)
		}
	}
	cancelled := superseded
	cancelled.SupersededBy = 0
	if got := Verdict([]Run{cancelled}, [][]Job{{ran("test", "success"), unrun}}); got != Failed {
		t.Fatalf("a run cancelled by no newer run: verdict = %q, want failed", got)
	}
}

// A superseded run never stands for its key. The latest run not superseded
// does, whichever the forge numbered last; the newest superseded run numbered
// after it is counted beside it and fails the commit only for a job of it that
// ran and failed; an older superseded run is history, however many there are.
func TestASupersededRunNeverStandsForItsKey(t *testing.T) {
	ran := func(name, conclusion string) Job {
		return Job{Name: name, Status: "completed", Conclusion: conclusion, Steps: []Step{{Number: 1}}}
	}
	unrun := Job{Name: "test", Status: "completed", Conclusion: "cancelled"}
	green := Run{ID: 840, Number: 40, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "success"}
	later := Run{ID: 841, Number: 41, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "cancelled", SupersededBy: 842}
	earlier := later
	earlier.ID, earlier.Number = 839, 39
	if got := Counted([]Run{later, green, earlier}); len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("counted = %v, want the green run, then the superseded run numbered after it", got)
	}
	if got := Verdict([]Run{green, later}, [][]Job{{ran("test", "success")}, {ran("build", "success"), unrun}}); got != Passed {
		t.Fatalf("a later superseded run hid the green run: %q", got)
	}
	if got := Verdict([]Run{green, later}, [][]Job{{ran("test", "success")}, {ran("build", "failure"), unrun}}); got != Failed {
		t.Fatalf("a later superseded run's failed job was not counted: %q", got)
	}
	if got := Verdict([]Run{green, earlier}, [][]Job{{ran("test", "success")}, {ran("build", "failure"), unrun}}); got != Passed {
		t.Fatalf("a superseded run before the green one was counted: %q", got)
	}
	// A head moved many times: one superseded run of the key is counted, the newest.
	moved := make([]Run, 0, 50)
	for n := range 50 {
		r := later
		r.ID, r.Number = int64(900+n), 100+n
		moved = append(moved, r)
	}
	if got := Counted(moved); len(got) != 1 || got[0] != 49 {
		t.Fatalf("counted = %v, want only the newest superseded run", got)
	}
	if got := Counted(append(moved, green)); len(got) != 2 || got[0] != 50 || got[1] != 49 {
		t.Fatalf("counted = %v, want the green run, then the newest superseded run", got)
	}
}

// A superseded run always has a job that never ran: the forge marks an attempt
// superseded only when it cancelled one of its queued jobs. So its jobs that
// ran passing prove the build, never the test: the commit is not green. A green
// tag run beside it is still green.
func TestRedSupersededPartialRunIsNotGreen(t *testing.T) {
	ran := func(name, conclusion string) Job {
		return Job{Name: name, Status: "completed", Conclusion: conclusion, Steps: []Step{{Number: 1, Name: "run", Status: "completed", Conclusion: conclusion}}}
	}
	sup := Run{ID: 900, Number: 90, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "cancelled", SupersededBy: 901}
	build := ran("build", "success")
	test := Job{Name: "test", Status: "completed", Conclusion: "cancelled"}
	if got := Verdict([]Run{sup}, [][]Job{{build, test}}); got == Passed {
		t.Errorf("superseded run, build passed, test never ran: verdict = %q (green without test)", got)
	}
	tag := Run{ID: 902, Number: 91, Attempt: 1, Workflow: "cicd.yml", Ref: "v1.2.3", Event: "push", Status: "completed", Conclusion: "success"}
	if got := Verdict([]Run{sup, tag}, [][]Job{{build, test}, {ran("build", "success"), ran("test", "success")}}); got != Passed {
		t.Errorf("superseded branch run beside a green tag run: %q, want passed", got)
	}
}

// Two pull requests of one commit are counted apart by their numbers, whatever
// head_branch the forge writes for them, so one's green run never hides the
// other's red one.
func TestTwoPullRequestsOfOneCommitAreCountedApart(t *testing.T) {
	red := verdictRun{Run{ID: 830, Number: 30, Attempt: 1, Workflow: "cicd.yml", Event: "pull_request", Pull: 12, Status: "completed", Conclusion: "failure"}, nil}
	green := verdictRun{Run{ID: 831, Number: 31, Attempt: 1, Workflow: "cicd.yml", Event: "pull_request", Pull: 13, Status: "completed", Conclusion: "success"}, nil}
	if got := verdictOf(green, red); got != Failed {
		t.Fatalf("pull request 13's green run hid pull request 12's red one: %q", got)
	}
	again := red
	again.ID, again.Number, again.Conclusion = 832, 32, "success"
	if got := verdictOf(green, red, again); got != Passed {
		t.Fatalf("pull request 12's newer green run did not stand: %q", got)
	}
}

// Counted reads one superseded run of a key, the newest; an older one is left
// out unread, and a job of it may have failed. Run 70 passed; 71 was superseded
// after lint ran and failed; 73 was superseded before anything ran. Counting 73
// alone would read "passed" over lint's failure, so the commit is not proven: it
// is none. A key with no run not superseded is the same beside a green tag run.
func TestRedCapHidesAnOlderSupersededFailure(t *testing.T) {
	ran := func(name, conclusion string) Job {
		return Job{Name: name, Status: "completed", Conclusion: conclusion, Steps: []Step{{Number: 1}}}
	}
	unrun := Job{Name: "test", Status: "completed", Conclusion: "cancelled"}
	run := func(id int64, n int, conclusion string, by int64) Run {
		return Run{ID: id, Number: n, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: conclusion, SupersededBy: by}
	}
	green, lint, nothing := run(70, 70, "success", 0), run(71, 71, "cancelled", 72), run(73, 73, "cancelled", 74)
	lint.StartedAt = time.Unix(1_800_000_000, 0) // its lint ran
	jobs := [][]Job{{ran("lint", "success"), ran("test", "success")}, {ran("lint", "failure"), unrun}, {unrun}}
	if got := Verdict([]Run{green, lint, nothing}, jobs); got != None {
		t.Fatalf("a pass beside an unread superseded run with a failed job: verdict = %q, want none", got)
	}
	if got := Verdict([]Run{green, nothing}, [][]Job{jobs[0], jobs[2]}); got != Passed {
		t.Fatalf("a pass beside one superseded run that ran nothing: verdict = %q, want passed", got)
	}
	tag := Run{ID: 75, Number: 75, Attempt: 1, Workflow: "cicd.yml", Ref: "v1.2.3", Event: "push", Status: "completed", Conclusion: "success"}
	if got := Verdict([]Run{tag, lint, nothing}, [][]Job{jobs[0], jobs[1], jobs[2]}); got != None {
		t.Fatalf("a green tag run beside two superseded branch runs: verdict = %q, want none", got)
	}
	if got := Counted([]Run{green, lint, nothing}); len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Fatalf("counted = %v, want the green run and the newest superseded run, no more", got)
	}
}

// A release commit: tag run green; main moved off and back twice, and both main
// runs were superseded while queued, before any job started (first attempt,
// no start time). No job of either can speak, read or unread.
func TestRedUnstartedSupersededRunsLeaveTagGreen(t *testing.T) {
	unrun := Job{Name: "test", Status: "completed", Conclusion: "cancelled"}
	tag := Run{ID: 75, Number: 75, Attempt: 1, Workflow: "cicd.yml", Ref: "", Event: "push", Status: "completed", Conclusion: "success", StartedAt: time.Unix(1_800_000_000, 0)}
	m1 := Run{ID: 76, Number: 76, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "cancelled", SupersededBy: 77}
	m2 := Run{ID: 78, Number: 78, Attempt: 1, Workflow: "cicd.yml", Ref: "main", Event: "push", Status: "completed", Conclusion: "cancelled", SupersededBy: 79}
	ran := Job{Name: "test", Status: "completed", Conclusion: "success", Steps: []Step{{Number: 1}}}
	got := Verdict([]Run{tag, m1, m2}, [][]Job{{ran}, nil, {unrun}})
	t.Logf("tag green + two never-started superseded main runs: %q", got)
	if got != Passed {
		t.Errorf("verdict = %q, want passed: neither superseded run ever started", got)
	}
	m1.Attempt = 2 // a re-run may carry jobs that ran in its first attempt
	if got := Verdict([]Run{tag, m1, m2}, [][]Job{{ran}, nil, {unrun}}); got != None {
		t.Errorf("a pass beside an unread superseded re-run: verdict = %q, want none", got)
	}
}
