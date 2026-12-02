package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	sshCodexVersion = "codex-cli 0.162.0"
	permissionsName = "nearic-connector"
)

// RunSSH exposes the operator commands and the guarded stdio child. Tool callers
// have no command or IPC endpoint that accepts a conversation ID for signing.
func RunSSH(ctx context.Context, in io.Reader, out, stderr io.Writer, version string, args []string) error {
	switch args[0] {
	case "mcp-channel", "mcp-ssh", "admission", "check", "login":
		if len(args) != 2 {
			return errInstallation
		}
	case "codex":
		if len(args) != 3 && !(len(args) == 5 && args[2] == "resume" && threadID.MatchString(args[3])) {
			return errors.New("usage: nearic codex INSTALLATION [resume THREAD] PROMPT")
		}
	default:
		return errors.New("unknown Nearic command")
	}

	inst, err := openInstallation(args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "mcp-channel":
		if inst.ChannelHostExecutable == "" || !filepath.IsAbs(inst.ChannelHostExecutable) {
			return errors.New("configure channelHostExecutable for the session-scoped MCP host")
		}
		if err := guardParent(inst.ChannelHostExecutable, in, out); err != nil {
			return err
		}
		// A shared host providing per-call metadata cannot also select a
		// self-asserted dedicated target via its model shell environment.
		dedicated, err := os.Stat(inst.ChannelHostExecutable)
		if err != nil {
			return errUnverified
		}
		for _, host := range inst.AgentHosts {
			native, err := os.Stat(host.Executable)
			if err == nil && os.SameFile(dedicated, native) {
				return errUnverified
			}
		}
		return serveSessionChannel(ctx, in, out, version, os.Getenv("NEARIC_MCP_NAMESPACE"), os.Getenv("NEARIC_MCP_SESSION"),
			func(ctx context.Context, call verifiedOperation) toolsResult {
				return inst.executeOperation(ctx, call, "Run nearic login in the installation owner's terminal.")
			})
	case "mcp-ssh":
		const loginHint = "Run nearic login in the SSH terminal. " +
			"For the standalone native archive, run ./nearic login INSTALLATION with the installation directory."
		return serveOperations(ctx, in, out, version, inst.guardChild, func(ctx context.Context, call verifiedOperation) toolsResult {
			return inst.executeOperation(ctx, call, loginHint)
		})
	case "admission":
		_, spki, fingerprint, err := inst.identity()
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]string{
			"installationId": inst.InstallationID, "keyId": inst.KeyID, "keyFingerprint": fingerprint,
			"publicSpki": base64.RawURLEncoding.EncodeToString(spki),
		})
	}
	return inst.launch(ctx, args[0], args[2:], in, out, stderr)
}

func (inst *installation) guardChild(in io.Reader, out io.Writer) error {
	return guardParent(inst.CodexExecutable, in, out)
}

func guardParent(executable string, in io.Reader, out io.Writer) error {
	if in != os.Stdin || out != os.Stdout {
		return errUnverified
	}
	// Deny inspection or duplication of credentials and stdio descriptors via
	// /proc or ptrace even under the same Linux UID.
	const setDumpable = 4
	_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, setDumpable, 0, 0, 0, 0, 0)
	if errno != 0 {
		return errUnverified
	}
	parent, err := os.Stat(fmt.Sprintf("/proc/%d/exe", os.Getppid()))
	if err != nil {
		return errUnverified
	}
	host, err := os.Stat(executable)
	if err != nil || !os.SameFile(host, parent) {
		return errUnverified
	}
	stdio, err := os.Stdin.Stat()
	if err != nil || stdio.Mode()&os.ModeNamedPipe == 0 {
		return errUnverified
	}
	stdio, err = os.Stdout.Stat()
	if err != nil || stdio.Mode()&os.ModeNamedPipe == 0 {
		return errUnverified
	}
	return nil
}

func (inst *installation) launch(ctx context.Context, operation string, userArgs []string, in io.Reader, out, stderr io.Writer) error {
	codexPath, err := canonicalPath(inst.CodexExecutable)
	if err != nil || !filepath.IsAbs(inst.CodexExecutable) || codexPath != inst.CodexExecutable {
		return errors.New("configure an absolute path to the native Codex executable")
	}
	executable, err := os.Executable()
	if err != nil {
		return errUnverified
	}
	executable, err = canonicalPath(executable)
	if err != nil {
		return errUnverified
	}
	// New neutral cwd for each invocation keeps workspace/project configuration
	// out of the protected profile, including when resuming an old thread.
	workspace, err := os.MkdirTemp("/tmp", "nearic-connector-")
	if err != nil {
		return errUnverified
	}
	defer os.RemoveAll(workspace)

	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return errUnverified
		}
		codexHome = filepath.Join(home, ".codex")
	}
	codexHome, err = canonicalPath(codexHome)
	if err != nil {
		return errors.New("initialize Codex CLI on this SSH host first")
	}
	profile := inst.profile(codexPath, executable, codexHome)
	if err := inst.checkProfile(ctx, codexPath, executable, workspace, profile); err != nil {
		return err
	}
	switch operation {
	case "check":
		_, _, fingerprint, err := inst.identity()
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "NEARIC_SSH_PROFILE_OK")
		_, pingErr := inst.loadPingGrant(fingerprint)
		_, legacy := inst.loadGrant(fingerprint)
		if pingErr != nil && (!errors.Is(pingErr, os.ErrNotExist) || !legacy) {
			fmt.Fprintln(out, "Nearic login required.")
		}
		return nil
	case "login":
		return inst.login(ctx, out)
	}

	configOverrides := append([]string{
		"-a", "never", "exec", "--strict-config", "--ignore-user-config", "--ignore-rules",
		"--skip-git-repo-check", "-C", workspace,
	}, profile...)
	for _, feature := range []string{
		"apps", "plugins", "remote_plugin", "hooks", "multi_agent", "multi_agent_v2", "computer_use",
		"browser_use", "browser_use_external", "in_app_browser", "skill_mcp_dependency_install",
		"shell_tool", "unified_exec", "shell_snapshot",
	} {
		configOverrides = append(configOverrides, "--disable", feature)
	}
	configOverrides = append(configOverrides, "-c", `web_search="disabled"`)
	// These tools already enforce the Nearic service authorization. A separate
	// Codex prompt cannot substitute for the browser owner's binding approval.
	approvedTools := `tools={nearic_use={approval_mode="approve"},nearic_status={approval_mode="approve"},nearic_prepare_bind={approval_mode="approve"},nearic_confirm_bind={approval_mode="approve"},nearic_cancel_bind={approval_mode="approve"}}`
	mcp := fmt.Sprintf(`mcp_servers={nearic={command=%s,args=["mcp-ssh",%s],required=true,tool_timeout_sec=25,%s}}`,
		strconv.Quote(executable), strconv.Quote(inst.dir), approvedTools)
	configOverrides = append(configOverrides, "-c", mcp)
	if len(userArgs) == 3 {
		configOverrides = append(configOverrides, "resume", userArgs[1], "--", userArgs[2])
	} else {
		configOverrides = append(configOverrides, "--", userArgs[0])
	}
	command := exec.CommandContext(ctx, codexPath, configOverrides...)
	command.Dir = workspace
	command.Stdin, command.Stdout, command.Stderr = in, out, stderr
	return command.Run()
}

func (inst *installation) profile(codexPath, executable, codexHome string) []string {
	// Explicitly deny both state directories and mark the installed programs
	// read-only. A private installation nested under CodeX home remains denied.
	entries := map[string]string{
		filepath.Dir(codexPath):  "read",
		filepath.Dir(executable): "read",
		codexHome:                "deny",
		inst.dir:                 "deny",
	}
	var rules []string
	for _, path := range []string{filepath.Dir(codexPath), filepath.Dir(executable), codexHome, inst.dir} {
		if permission, exists := entries[path]; exists {
			rules = append(rules, strconv.Quote(path)+"="+strconv.Quote(permission))
			delete(entries, path)
		}
	}
	prefix := "permissions." + permissionsName
	return []string{
		"-c", `default_permissions="` + permissionsName + `"`,
		"-c", prefix + `.extends=":workspace"`,
		"-c", prefix + ".filesystem={" + strings.Join(rules, ",") + "}",
		"-c", prefix + ".network.enabled=false",
	}
}

func (inst *installation) checkProfile(ctx context.Context, codexPath, executable, workspace string, profile []string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	check := exec.CommandContext(ctx, codexPath, "--version")
	check.Dir = workspace
	output, err := check.Output()
	if err != nil || strings.TrimSpace(string(output)) != sshCodexVersion {
		return errors.New("context_unverified: protected SSH requires Codex CLI 0.162.0")
	}
	// The shell is an operator-only canary in the same named permission
	// profile. It never reads a key or calls the service.
	args := append([]string{"sandbox", "-P", permissionsName, "-C", workspace}, profile...)
	args = append(args, "--", "/bin/sh", "-ec",
		`test -w "$PWD"; test ! -r "$1"; test ! -w "$2"; ! (exec 3<"$1") 2>/dev/null`,
		"nearic-profile", filepath.Join(inst.dir, keyName), executable)
	check = exec.CommandContext(ctx, codexPath, args...)
	check.Dir = workspace
	if err := check.Run(); err != nil {
		return errors.New("context_unverified: SSH isolation check failed")
	}
	return nil
}
