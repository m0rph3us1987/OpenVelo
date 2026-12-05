package docker

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/filters"
)

// hostPruneInterval is the minimum time between two host prunes. The prune
// walks the whole daemon, so it must not run after every single job.
var hostPruneInterval = 10 * time.Minute

var lastHostPrune time.Time

// PruneHostResources frees the host resources that no job needs any more:
// volumes that no container uses, dangling (untagged) images and the build
// cache older than a day.
//
// It deliberately does NOT remove unused-but-tagged images: the workload
// images a project builds (for example the DataWiz SQL compute image) are
// tagged and pulled by the agent at run time, so `docker image prune -a`
// would force a rebuild of exactly the images that are expensive to build.
//
// The project volumes (`project-<id>`) are not touched: they hold the
// toolchain caches of the running projects.
func (m *Manager) PruneHostResources(ctx context.Context) {
	if m.useDockerCli {
		m.pruneHostResourcesCli()
		return
	}
	if m.cli == nil {
		return
	}
	if time.Since(lastHostPrune) < hostPruneInterval {
		return
	}
	lastHostPrune = time.Now()

	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if report, err := m.cli.VolumesPrune(pctx, filters.Args{}); err == nil && len(report.VolumesDeleted) > 0 {
		fmt.Printf("[docker] Pruned %d unused volume(s)\n", len(report.VolumesDeleted))
	}
	if report, err := m.cli.ImagesPrune(pctx, filters.Args{}); err == nil && len(report.ImagesDeleted) > 0 {
		fmt.Printf("[docker] Pruned %d dangling image(s)\n", len(report.ImagesDeleted))
	}
	opts := types.BuildCachePruneOptions{
		KeepStorage: 0,
		All:         false,
		Filters:     filters.NewArgs(filters.Arg("until", "24h")),
	}
	if report, err := m.cli.BuildCachePrune(pctx, opts); err == nil && len(report.CachesDeleted) > 0 {
		fmt.Printf("[docker] Pruned %d build cache entries\n", len(report.CachesDeleted))
	}
}

func (m *Manager) pruneHostResourcesCli() {
	if time.Since(lastHostPrune) < hostPruneInterval {
		return
	}
	lastHostPrune = time.Now()

	for _, args := range [][]string{
		{"volume", "prune", "-f"},
		{"image", "prune", "-f"},
		{"builder", "prune", "-f", "--filter", "until=24h"},
	} {
		cmd := exec.Command("docker", args...)
		if out, err := cmd.CombinedOutput(); err == nil {
			if s := trimOutput(string(out)); s != "" {
				fmt.Printf("[docker] %s: %s\n", args[0], s)
			}
		}
	}
}

// trimOutput collapses the multi-line prune report into one line.
func trimOutput(s string) string {
	out := ""
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if out != "" {
			out += "; "
		}
		out += line
	}
	return out
}
