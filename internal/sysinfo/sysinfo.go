// Package sysinfo detects information about the local node.
package sysinfo

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"vitals/internal/model"
)

// Version of the agent.
var Version = "1.0.0"

func read(p string) string {
	b, _ := os.ReadFile(p)
	return strings.TrimSpace(string(b))
}

// MachineGUID returns a persistent node id stored in dataDir.
func MachineGUID(dataDir string) string {
	p := filepath.Join(dataDir, "machine-guid")
	if g := read(p); len(g) >= 32 {
		return g
	}
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	g := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
	os.WriteFile(p, []byte(g+"\n"), 0o644)
	return g
}

func charsToString(ca []int8) string {
	var b strings.Builder
	for _, c := range ca {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c))
	}
	return b.String()
}

// Detect gathers node information.
func Detect(procRoot, hostname, dataDir string, labels map[string]string) model.HostInfo {
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	h := model.HostInfo{GUID: MachineGUID(dataDir), Hostname: hostname, Arch: runtime.GOARCH, Cores: runtime.NumCPU(), AgentVersion: Version, Labels: labels}
	osr := map[string]string{}
	// In a container with the host's /proc at /host/proc, the host's
	// os-release is expected at /host/etc/os-release.
	osRelease := read(filepath.Join(filepath.Dir(procRoot), "etc/os-release"))
	if osRelease == "" {
		osRelease = read("/etc/os-release")
	}
	for _, l := range strings.Split(osRelease, "\n") {
		if i := strings.Index(l, "="); i > 0 {
			osr[l[:i]] = strings.Trim(l[i+1:], `"`)
		}
	}
	h.OS = osr["NAME"]
	if h.OS == "" {
		h.OS = runtime.GOOS
	}
	h.OSVersion = osr["VERSION_ID"]
	if pn := osr["PRETTY_NAME"]; pn != "" {
		h.OS = pn
	}
	var u syscall.Utsname
	if syscall.Uname(&u) == nil {
		h.Kernel = charsToString(u.Sysname[:]) + " " + charsToString(u.Release[:])
	}
	for _, l := range strings.Split(read(filepath.Join(procRoot, "cpuinfo")), "\n") {
		if strings.HasPrefix(l, "model name") {
			if i := strings.Index(l, ":"); i > 0 {
				h.CPUModel = strings.TrimSpace(l[i+1:])
				break
			}
		}
	}
	for _, l := range strings.Split(read(filepath.Join(procRoot, "meminfo")), "\n") {
		if strings.HasPrefix(l, "MemTotal:") {
			f := strings.Fields(l)
			if len(f) > 1 {
				kb, _ := strconv.ParseInt(f[1], 10, 64)
				h.RAMBytes = kb * 1024
			}
		}
	}
	for _, l := range strings.Split(read(filepath.Join(procRoot, "stat")), "\n") {
		if strings.HasPrefix(l, "btime ") {
			h.BootTime, _ = strconv.ParseInt(strings.TrimPrefix(l, "btime "), 10, 64)
		}
	}
	// virtualization / container hints
	prod := strings.ToLower(read("/sys/class/dmi/id/product_name") + " " + read("/sys/class/dmi/id/sys_vendor"))
	switch {
	case strings.Contains(prod, "kvm") || strings.Contains(prod, "qemu"):
		h.Virtualization = "kvm"
	case strings.Contains(prod, "vmware"):
		h.Virtualization = "vmware"
	case strings.Contains(prod, "virtualbox"):
		h.Virtualization = "oracle"
	case strings.Contains(prod, "hyper-v") || strings.Contains(prod, "microsoft"):
		h.Virtualization = "microsoft"
	case strings.Contains(prod, "amazon ec2"):
		h.Virtualization = "amazon"
	case strings.Contains(prod, "google"):
		h.Virtualization = "google"
	case strings.Contains(read(filepath.Join(procRoot, "cpuinfo")), " hypervisor"):
		h.Virtualization = "vm"
	default:
		h.Virtualization = "none"
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		h.Container = "docker"
	} else if _, err := os.Stat("/run/.containerenv"); err == nil {
		h.Container = "podman"
	} else if strings.Contains(read("/proc/1/cgroup"), "kubepods") {
		h.Container = "kubernetes"
	} else {
		h.Container = "none"
	}
	return h
}
