package container

import (
	"regexp"
	"strings"

	"github.com/prometheus/procfs"
)

// Container IDs are 64 hex characters (docker/containerd/CRI-O) or, less commonly, the
// 12-character short form. They appear as a *path component*, never as an arbitrary
// substring, which is what makes matching on them reliable.
var (
	reFullID  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	reShortID = regexp.MustCompile(`^[0-9a-fA-F]{12}$`)

	// Container-scoped cgroup suffixes: "docker-<id>.scope",
	// "cri-containerd-<id>.scope", "crio-<id>.scope", "cri-containerd-<id>.cri".
	reScopeID = regexp.MustCompile(`^(?:docker|cri-containerd|crio|containerd|libpod)-([0-9a-fA-F]{64}|[0-9a-fA-F]{12})\.(?:scope|cri)$`)
)

// runtimeMarkers are checked in order, most specific first, so a path mentioning
// several markers is attributed to the most specific runtime.
var runtimeMarkers = []struct {
	marker  string
	runtime string
}{
	{"crio", "kubernetes"},
	{"cri-containerd", "containerd"},
	{"containerd", "containerd"},
	{"libpod", "podman"},
	{"podman", "podman"},
	{"docker", "docker"},
	{"kubepods", "kubernetes"},
}

// Info describes the container (if any) a process belongs to.
type Info struct {
	Runtime     string // "host" when the process is not in a container
	ContainerID string
}

// Detect reads cgroup info for a process and returns runtime/container details.
func Detect(p procfs.Proc) Info {
	cgroups, err := p.Cgroups()
	if err != nil {
		return Info{Runtime: "host"}
	}

	best := Info{Runtime: "host"}
	for _, cg := range cgroups {
		info := DetectFromPath(cg.Path)
		if info.ContainerID != "" {
			return info
		}
		if info.Runtime != "host" && best.Runtime == "host" {
			best = info
		}
	}
	return best
}

// DetectFromPath parses a cgroup path string directly (also used by tests).
//
// Matching is component-based on purpose. An earlier version took the first run of
// 12-or-64 hex characters anywhere in the path, which produced false positives: a
// systemd host path such as
// "/kubepods-besteffort-pod8a3f12b4c5d6.slice/user.slice" or a device path containing a
// 12-hex serial number was reported as a container ID. Requiring the candidate to be a
// whole path component (or a recognised "<runtime>-<id>.scope" suffix) removes that
// class of error.
func DetectFromPath(path string) Info {
	info := Info{Runtime: "host"}
	if path == "" {
		return info
	}

	for _, m := range runtimeMarkers {
		if strings.Contains(path, m.marker) {
			info.Runtime = m.runtime
			break
		}
	}

	lower := strings.ToLower(path)
	segs := strings.Split(lower, "/")

	for _, seg := range segs {
		if seg == "" {
			continue
		}
		if sub := reScopeID.FindStringSubmatch(seg); len(sub) > 1 {
			return withID(info, sub[1])
		}
		// A bare 64-hex component is unambiguously a container ID. A bare 12-hex
		// component is not (short IDs collide with hashes, pod UID fragments and
		// device serial numbers), so it is only accepted below, and only when the
		// cgroup is already known to be container-scoped.
		if reFullID.MatchString(seg) {
			return withID(info, seg)
		}
	}

	if info.Runtime != "host" {
		for i := len(segs) - 1; i >= 0; i-- {
			seg := strings.TrimSuffix(segs[i], ".scope")
			if seg == "" {
				continue
			}
			if reShortID.MatchString(seg) {
				return withID(info, seg)
			}
		}
	}

	return info
}

func withID(info Info, id string) Info {
	info.ContainerID = strings.ToLower(id)
	if info.Runtime == "host" {
		info.Runtime = "containerd"
	}
	return info
}
