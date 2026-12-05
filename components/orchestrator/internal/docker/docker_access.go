package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	containerTypes "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	imageTypes "github.com/docker/docker/api/types/image"
	volumeTypes "github.com/docker/docker/api/types/volume"
)

const (
	// dockerAccessLabel marks an agent container that was given the host
	// Docker socket; its value is the agent container name, which is also
	// the owner key for everything the agent creates.
	dockerAccessLabel = "openvelo.docker-access"
	// agentOwnerLabel is injected by the agent2 `docker` wrapper into
	// every container/image the agent creates (value = agent name).
	agentOwnerLabel   = "openvelo.agent"
	composeProjectLbl = "com.docker.compose.project"
	defaultDockerSock = "/var/run/docker.sock"
)

// dockerAccessProvisioning returns the extra binds, env and labels for an
// agent/tester container that may use the host Docker daemon (DooD).
// No-op when access is disabled or for Windows containers.
func dockerAccessProvisioning(allow, isWindowsContainer bool, containerName string) (binds []string, env []string, labels map[string]string) {
	if !allow || isWindowsContainer {
		return nil, nil, nil
	}
	sock := os.Getenv("OPENVELO_DOCKER_SOCKET_HOST_PATH")
	if sock == "" {
		sock = defaultDockerSock
	}
	binds = []string{fmt.Sprintf("%s:/var/run/docker.sock:rw", sock)}
	env = []string{
		"OPENVELO_DOCKER=1",
		"OPENVELO_AGENT_NAME=" + containerName,
		"COMPOSE_PROJECT_NAME=" + containerName,
	}
	labels = map[string]string{dockerAccessLabel: containerName}
	return binds, env, labels
}

// agentResourceFilters returns the label filters (as `key=value`) that
// select resources owned by the given agent.
func agentResourceFilters(agentName string) []string {
	return []string{
		agentOwnerLabel + "=" + agentName,
		composeProjectLbl + "=" + agentName,
	}
}

// CleanupAgentDocker removes every container, image, network and volume
// that a Docker-enabled agent created on the host daemon. It is a no-op
// for agents spawned without Docker access and is safe to call repeatedly.
func (m *Manager) CleanupAgentDocker(containerID string) {
	if containerID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if m.useDockerCli {
		m.cleanupAgentDockerCli(ctx, containerID)
		return
	}
	if m.cli == nil {
		return
	}
	info, err := m.cli.ContainerInspect(ctx, containerID)
	if err != nil || info.Config == nil {
		return
	}
	name := info.Config.Labels[dockerAccessLabel]
	if name == "" {
		return
	}
	for _, f := range agentResourceFilters(name) {
		args := filters.NewArgs(filters.Arg("label", f))
		if list, err := m.cli.ContainerList(ctx, containerTypes.ListOptions{All: true, Filters: args}); err == nil {
			for _, c := range list {
				if c.ID == info.ID {
					continue
				}
				if err := m.cli.ContainerRemove(ctx, c.ID, containerTypes.RemoveOptions{Force: true, RemoveVolumes: true}); err == nil {
					fmt.Printf("[docker] Removed agent-spawned container %s (%s)\n", c.ID[:12], name)
				}
			}
		}
	}
	for _, f := range agentResourceFilters(name) {
		args := filters.NewArgs(filters.Arg("label", f))
		if imgs, err := m.cli.ImageList(ctx, imageTypes.ListOptions{All: true, Filters: args}); err == nil {
			for _, img := range imgs {
				if _, err := m.cli.ImageRemove(ctx, img.ID, imageTypes.RemoveOptions{Force: true, PruneChildren: true}); err == nil {
					fmt.Printf("[docker] Removed agent-built image %s (%s)\n", img.ID, name)
				}
			}
		}
		if nets, err := m.cli.NetworkList(ctx, types.NetworkListOptions{Filters: args}); err == nil {
			for _, n := range nets {
				_ = m.cli.NetworkRemove(ctx, n.ID)
			}
		}
		if vols, err := m.cli.VolumeList(ctx, volumeTypes.ListOptions{Filters: args}); err == nil {
			for _, v := range vols.Volumes {
				_ = m.cli.VolumeRemove(ctx, v.Name, true)
			}
		}
	}
	// Compose-built images are named <project>-<service>.
	refArgs := filters.NewArgs(filters.Arg("reference", name+"-*"))
	if imgs, err := m.cli.ImageList(ctx, imageTypes.ListOptions{Filters: refArgs}); err == nil {
		for _, img := range imgs {
			_, _ = m.cli.ImageRemove(ctx, img.ID, imageTypes.RemoveOptions{Force: true, PruneChildren: true})
		}
	}
}

func (m *Manager) cleanupAgentDockerCli(ctx context.Context, containerID string) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{index .Config.Labels \""+dockerAccessLabel+"\"}}", containerID).Output()
	if err != nil {
		return
	}
	name := strings.TrimSpace(string(out))
	if name == "" || name == "<no value>" {
		return
	}
	list := func(args ...string) []string {
		out, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			return nil
		}
		return strings.Fields(string(out))
	}
	run := func(args ...string) {
		_ = exec.CommandContext(ctx, "docker", args...).Run()
	}
	for _, f := range agentResourceFilters(name) {
		var ids []string
		for _, id := range list("ps", "-aq", "--no-trunc", "--filter", "label="+f) {
			if !strings.HasPrefix(id, containerID) {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			run(append([]string{"rm", "-f", "-v"}, ids...)...)
		}
	}
	for _, f := range agentResourceFilters(name) {
		if ids := list("images", "-aq", "--filter", "label="+f); len(ids) > 0 {
			run(append([]string{"rmi", "-f"}, ids...)...)
		}
		if ids := list("network", "ls", "-q", "--filter", "label="+f); len(ids) > 0 {
			run(append([]string{"network", "rm"}, ids...)...)
		}
		if ids := list("volume", "ls", "-q", "--filter", "label="+f); len(ids) > 0 {
			run(append([]string{"volume", "rm", "-f"}, ids...)...)
		}
	}
	if ids := list("images", "-q", "--filter", "reference="+name+"-*"); len(ids) > 0 {
		run(append([]string{"rmi", "-f"}, ids...)...)
	}
}
