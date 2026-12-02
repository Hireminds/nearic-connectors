package codex

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The host must be enrolled by the installation owner and must keep this
// installation outside its agent tools' filesystem access. For inherited pipes,
// verify the complementary descriptor in the real parent, not its process name.
func admitAgent(dir string, in io.Reader, out io.Writer) (agentHost, operationExecutor) {
	if in != os.Stdin || out != os.Stdout {
		return agentHost{}, nil
	}
	const setDumpable = 4
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, setDumpable, 0, 0, 0, 0, 0); errno != 0 {
		return agentHost{}, nil
	}
	pid := os.Getppid()
	if pid <= 1 || !hostStream(0, pid, syscall.O_WRONLY) || !hostStream(1, pid, syscall.O_RDONLY) {
		return agentHost{}, nil
	}
	exe, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return agentHost{}, nil
	}
	inst, err := openInstallation(dir)
	if err != nil {
		return agentHost{}, nil
	}
	host, ok := inst.agentForExecutable(pid, exe)
	if !ok || os.Getppid() != pid {
		return agentHost{}, nil
	}
	return host, func(ctx context.Context, call verifiedOperation) toolsResult {
		return inst.executeOperation(ctx, call, "Run nearic owner login in the installation owner's terminal.")
	}
}

func (inst *installation) agentForExecutable(pid int, parent os.FileInfo) (agentHost, bool) {
	var selected agentHost
	for _, host := range inst.AgentHosts {
		if !filepath.IsAbs(host.Executable) {
			continue
		}
		exe, err := os.Stat(host.Executable)
		if err != nil || !os.SameFile(exe, parent) {
			continue
		}
		if !exe.Mode().IsRegular() || exe.Mode().Perm()&0002 != 0 {
			return agentHost{}, false
		}
		switch host.Platform {
		case "codex":
			if host.Profile != "" {
				return agentHost{}, false
			}
			profile, ok := verifiedProfile(pid, host.ProfileDirectory, "CODEX_HOME", ".codex")
			if !ok {
				continue
			}
			host.ProfileDirectory = profile
		case "opencode", "claude":
			if len(host.Profile) > 240 || host.Profile == "" || strings.TrimSpace(host.Profile) != host.Profile ||
				strings.IndexFunc(host.Profile, func(r rune) bool { return r < ' ' || r == 127 }) >= 0 {
				return agentHost{}, false
			}
			if host.Platform == "opencode" {
				if host.ProfileDirectory != "" || !ownsEndpoint(pid, host.Profile) {
					continue
				}
			} else {
				if host.ProfileDirectory == "" && host.Profile != "default" {
					continue
				}
				profile, ok := verifiedProfile(pid, host.ProfileDirectory, "CLAUDE_CONFIG_DIR", ".claude")
				if !ok {
					continue
				}
				host.ProfileDirectory = profile
			}
		default:
			return agentHost{}, false
		}
		if selected.Platform != "" {
			return agentHost{}, false
		}
		selected = host
	}
	return selected, selected.Platform != ""
}

// Read only the two non-secret fields needed to identify the actual parent's
// profile. No value from the calling agent shell participates in this decision.
func verifiedProfile(pid int, enrolled, variable, defaultDir string) (string, bool) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return "", false
	}
	defer f.Close()
	var home, profile string
	reader := bufio.NewReader(f)
	for {
		entry, err := reader.ReadString(0)
		entry = strings.TrimSuffix(entry, "\x00")
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME":
			home = value
		case variable:
			profile = value
		}
		if err != nil {
			if err != io.EOF {
				return "", false
			}
			break
		}
	}
	owner, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || !filepath.IsAbs(owner.HomeDir) {
		return "", false
	}
	standard := filepath.Join(owner.HomeDir, defaultDir)
	if enrolled == "" {
		enrolled = standard
	}
	if profile == "" {
		if !filepath.IsAbs(home) {
			return "", false
		}
		profile = filepath.Join(home, defaultDir)
	}
	if !filepath.IsAbs(enrolled) || !filepath.IsAbs(profile) {
		return "", false
	}
	want, err := os.Stat(enrolled)
	if err != nil || !want.IsDir() {
		return "", false
	}
	actual, err := os.Stat(profile)
	if err != nil || !os.SameFile(want, actual) {
		return "", false
	}
	if variable == "CODEX_HOME" {
		if standardDir, err := os.Stat(standard); err == nil && os.SameFile(standardDir, actual) {
			return "", true
		}
	}
	canonical, err := filepath.EvalSymlinks(enrolled)
	return canonical, err == nil
}

// A local OpenCode address includes the listening server. Several processes
// can run the same executable; a configured name or executable alone cannot
// distinguish their stores. Match the kernel's IPv4 listener to the parent.
func ownsEndpoint(pid int, endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname()).To4()
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if len(ip) != 4 || !ip.IsLoopback() || err != nil || port == 0 || u.String() != fmt.Sprintf("http://%s:%d", ip, port) {
		return false
	}
	base := fmt.Sprintf("/proc/%d", pid)
	f, err := os.Open(base + "/net/tcp")
	if err != nil {
		return false
	}
	defer f.Close()
	addr := fmt.Sprintf("%02X%02X%02X%02X:%04X", ip[3], ip[2], ip[1], ip[0], port)
	var inode string
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 10 || fields[1] != addr || fields[3] != "0A" {
			continue
		}
		if inode != "" {
			return false
		}
		inode = fields[9]
	}
	if s.Err() != nil || inode == "" {
		return false
	}
	descriptors, err := os.ReadDir(base + "/fd")
	if err != nil {
		return false
	}
	for _, fd := range descriptors {
		target, err := os.Readlink(base + "/fd/" + fd.Name())
		if err == nil && target == "socket:["+inode+"]" {
			return true
		}
	}
	return false
}

func hostStream(fd, pid, oppositeAccess int) bool {
	// Bun, used by Claude Code, supplies UNIX socket pairs. Peer credentials
	// are recorded by the kernel at creation and cannot be set via the request.
	if cred, err := syscall.GetsockoptUcred(fd, syscall.SOL_SOCKET, syscall.SO_PEERCRED); err == nil {
		return int(cred.Pid) == pid
	}
	link, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil || !strings.HasPrefix(link, "pipe:[") {
		return false
	}
	base := fmt.Sprintf("/proc/%d", pid)
	fds, err := os.ReadDir(base + "/fd")
	if err != nil {
		return false
	}
	for _, descriptor := range fds {
		name := descriptor.Name()
		other, err := os.Readlink(base + "/fd/" + name)
		if err != nil || other != link {
			continue
		}
		info, err := os.ReadFile(base + "/fdinfo/" + name)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(info), "\n") {
			value, found := strings.CutPrefix(line, "flags:")
			if !found {
				continue
			}
			flags, err := strconv.ParseUint(strings.TrimSpace(value), 8, 32)
			if err == nil && int(flags)&syscall.O_ACCMODE == oppositeAccess {
				return true
			}
		}
	}
	return false
}
