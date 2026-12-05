//go:build gbfssmoke

package job

// Real-gbfs smoke test, run by scripts/gbfs-smoke.sh inside a container
// with /dev/fuse, SYS_ADMIN and the gbfs binary:
//
//	go test -tags gbfssmoke -run TestGbfsSmoke -v ./internal/job

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGbfsSmoke(t *testing.T) {
	if _, _, err := CheckGbfs(); err != nil {
		t.Fatalf("gbfs check: %v", err)
	}
	for _, c := range []struct{ name, staging string }{
		{"local+remote staging", "staging"},
		{"remote-only staging", "release"},
		{"local-only staging", "develop"},
	} {
		t.Run(c.name, func(t *testing.T) {
			bare := origin(t, false)
			other := sharedClone(t, bare)
			commitFile(t, other, "release.txt", "r\n", "release") // remote-only branch
			shared := sharedClone(t, bare)
			git(t, shared, "branch", "staging", "origin/staging")
			git(t, shared, "branch", "develop", "origin/main")

			h := newHarness(t, &scripted{fn: delegating(call("write_file", map[string]string{"path": "smoke.txt", "content": "smoke\n"}), "done")})
			h.opts.RepoMode = RepoModeGbfs
			h.opts.SharedRepoPath = shared
			h.opts.Mounter = nil // the real gbfs
			t.Cleanup(func() {
				_ = exec.Command("fusermount3", "-u", h.opts.RepoPath).Run()
				_ = exec.Command("umount", "-l", h.opts.RepoPath).Run()
				time.Sleep(200 * time.Millisecond)
			})
			o := New(Config{RepoURL: bare, StagingBranch: c.staging, JobTitle: "smoke"}, h.opts).Run(context.Background())
			if o.Status != "success" {
				t.Fatalf("outcome %+v\n%s", o, h.log)
			}
			if got := git(t, bare, "show", o.Branch+":smoke.txt"); got != "smoke" {
				t.Fatalf("pushed smoke.txt = %q", got)
			}
			if len(h.prs) != 1 || h.prs[0].Target != c.staging {
				t.Fatalf("PRs %+v", h.prs)
			}
			if !strings.Contains(h.log.String(), "gbfs mount "+c.staging+" "+h.opts.RepoPath) {
				t.Fatalf("no gbfs mount in the log:\n%s", h.log)
			}
			if mounts, _ := exec.Command("sh", "-c", "grep "+filepath.Base(h.opts.RepoPath)+" /proc/mounts").Output(); len(mounts) == 0 {
				t.Logf("warning: %s not listed in /proc/mounts", h.opts.RepoPath)
			}
		})
	}
}
