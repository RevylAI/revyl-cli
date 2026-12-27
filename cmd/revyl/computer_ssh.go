package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/computerlink"
	"github.com/revyl/cli/internal/ui"
)

const (
	computerSSHSuffix    = ".revyl"
	computerSSHStateHome = "~/.revyl/ssh"
	computerSSHInclude   = "Include " + computerSSHStateHome + "/config"

	computerConnectionCloseTimeout = 5 * time.Second
	computerConnectionProbeTimeout = 20 * time.Second
	computerSSHStateTidyEvery      = 125 * time.Second
)

func newComputerSSHCommands() []*cobra.Command {
	shell := &cobra.Command{
		Use:   "ssh C1 [-- COMMAND...]",
		Short: "Open a terminal on a Mac computer over SSH",
		Long: `Open a terminal on a running Mac computer, or run one command there. Your
keyboard input, the command's stdout and stderr, and its exit code pass
through, so it works in a pipe.

After --, one argument runs as a shell command line; several are quoted and run
as one command. The session signs in as computer, with sudo, in the logged-in
desktop. It uses your machine's ssh and your Revyl login: there is no password
or key to set up, and the computer gets no public address.

The session ends when the computer stops or restarts, and within about two
minutes of losing your access to it. Files outside a saved computer's disk go
with the computer, as with any other command.

For scp, rsync, VS Code, Cursor and port forwarding, run
revyl computer ssh-config once.`,
		Example: `  revyl computer ssh C1
  revyl computer ssh build-mac -- sw_vers
  tar cz src | revyl computer ssh build-mac -- 'tar xz -C ~/work'`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || cmd.ArgsLenAtDash() == 0 {
				return errors.New("name the computer first: revyl computer ssh C1")
			}
			if len(args) > 1 && cmd.ArgsLenAtDash() != 1 {
				return errors.New("put the command after --: revyl computer ssh C1 -- COMMAND")
			}
			return nil
		},
		RunE: runComputerSSH,
	}
	shell.Flags().BoolP("tty", "t", false, "Give COMMAND a terminal, for programs such as vim or top")

	config := &cobra.Command{
		Use:   "ssh-config",
		Short: "Let ssh, scp, rsync, VS Code and Cursor reach your Mac computers",
		Long: `Set up this machine's ssh once, so every tool built on it reaches your Mac
computers as NAME.revyl or ID.revyl: ssh, scp, sftp, rsync, git, and the
Remote-SSH extension in VS Code and Cursor.

It writes ~/.revyl/ssh/config and adds one Include line at the top of
~/.ssh/config. Each connection goes through this CLI with your Revyl login, so
new computers need no further setup. Run it again after moving the CLI.`,
		Example: `  revyl computer ssh-config
  ssh build-mac.revyl
  scp app.zip build-mac.revyl:
  rsync -a src/ build-mac.revyl:src/
  ssh -L 3000:localhost:3000 build-mac.revyl
  code --remote ssh-remote+build-mac.revyl /Users/computer`,
		Args: cobra.NoArgs,
		RunE: runComputerSSHConfig,
	}
	config.Flags().Bool("print", false, "Print the ssh configuration instead of writing it")

	proxy := &cobra.Command{
		Use:    "ssh-proxy HOST",
		Short:  "Carry one ssh connection to a Mac computer (run by ssh)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE:   runComputerSSHProxy,
	}
	proxy.Flags().String("state", "", "Directory ssh reads this connection's keys from")
	return []*cobra.Command{shell, config, proxy}
}

// computerSSHHostConfig is the ssh configuration for *.revyl hosts. state is a
// directory as ssh_config spells it. ssh hands ProxyCommand to a shell and,
// before OpenSSH 9.6, accepts any host name, so the name is quoted and one that
// could end the quoting or split into arguments isn't a *.revyl host at all.
func computerSSHHostConfig(cmd *cobra.Command, state string, proxyArguments ...string) (string, error) {
	executable, err := exec.LookPath(os.Args[0])
	if err == nil {
		executable, err = filepath.Abs(executable)
	}
	if err != nil {
		return "", fmt.Errorf("couldn't find this CLI's own path: %w", err)
	}
	quote := remoteShellWord
	if runtime.GOOS == "windows" {
		quote = func(argument string) string { return `"` + filepath.ToSlash(argument) + `"` }
	}
	proxy := []string{strings.ReplaceAll(quote(executable), "%", "%%")}
	if commandDevMode(cmd) {
		proxy = append(proxy, "--dev")
	}
	proxy = append(proxy, "computer", "ssh-proxy")
	for _, argument := range proxyArguments {
		proxy = append(proxy, strings.ReplaceAll(quote(argument), "%", "%%"))
	}
	state = strings.ReplaceAll(state, "%", "%%")
	return fmt.Sprintf(`Host *%s "!*'*" "!* *" "!*	*"
  User computer
  Port 22
  ProxyCommand %s '%%n'
  IdentityFile "%s/%s"
  IdentitiesOnly yes
  IdentityAgent none
  PreferredAuthentications publickey
  UserKnownHostsFile "%s/%s"
  GlobalKnownHostsFile none
  HostKeyAlgorithms ssh-ed25519
  StrictHostKeyChecking yes
  UpdateHostKeys no
  ForwardAgent no
  ForwardX11 no
  ForwardX11Trusted no
  PermitLocalCommand no
  ServerAliveInterval 15
  ServerAliveCountMax 4
`, computerSSHSuffix, strings.Join(proxy, " "), state, computerlink.SSHKeyFile, state, computerlink.SSHKnownHostsFile), nil
}

func runComputerSSH(cmd *cobra.Command, args []string) error {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return errors.New("ssh isn't installed on this machine; install OpenSSH, or run commands with revyl computer exec")
	}
	invocation := &computerInvocation{}
	id, err := resolveComputerID(cmd, invocation, args[0])
	if err != nil {
		return err
	}
	completion := analytics.CommandCompletion{Domain: "computer", Properties: map[string]any{"entity_id": id.String()}}
	if invocation.addressedByName {
		completion.Properties["computer_addressed_by"] = "name"
	}
	analytics.SetCommandCompletion(cmd.Context(), completion)

	state, err := os.MkdirTemp("", "revyl-ssh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(state)
	spelled := filepath.ToSlash(state)
	config, err := computerSSHHostConfig(cmd, spelled, "--state", spelled)
	if err != nil {
		return err
	}
	configPath := filepath.Join(state, "config")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		return err
	}
	arguments := []string{"-F", configPath}
	if tty, _ := cmd.Flags().GetBool("tty"); tty {
		arguments = append(arguments, "-t")
	}
	arguments = append(arguments, id.String()+computerSSHSuffix)
	if len(args) > 1 {
		arguments = append(arguments, remoteShellCommandLine(args[1:]))
	}

	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	ctx, stop := signal.NotifyContext(context.WithoutCancel(cmd.Context()), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// #nosec G204 -- runs the ssh found on PATH with arguments built above.
	process := exec.CommandContext(ctx, sshPath, arguments...)
	process.Cancel = func() error { return process.Process.Signal(syscall.SIGTERM) }
	process.Stdin, process.Stdout, process.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = process.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	code := exit.ExitCode()
	if code < 0 {
		code = 255
	}
	completion.ExitCode = code
	cmd.SilenceErrors = true
	return &commandExitError{code: code, err: analytics.CompletedWithExitCode(fmt.Errorf("ssh ended with exit code %d", code), completion)}
}

func runComputerSSHConfig(cmd *cobra.Command, _ []string) error {
	config, err := computerSSHHostConfig(cmd, computerSSHStateHome)
	if err != nil {
		return err
	}
	if printOnly, _ := cmd.Flags().GetBool("print"); printOnly {
		_, err := fmt.Fprint(cmd.OutOrStdout(), config)
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	foreign, err := belongsToAnotherUser(home)
	if err != nil {
		return err
	}
	if foreign {
		return fmt.Errorf("%s belongs to another user, who couldn't read an SSH configuration written by you; run this as that user, without sudo, or use --print", home)
	}
	state := filepath.Join(home, ".revyl", "ssh")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(state, "config"), []byte(config), 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		return err
	}
	userConfig := filepath.Join(home, ".ssh", "config")
	if err := includeComputerSSHConfig(userConfig); err != nil {
		return fmt.Errorf("couldn't add %q to %s, which is unchanged; add it as the first line yourself: %w", computerSSHInclude, userConfig, err)
	}
	ui.PrintSuccess("Your Mac computers are reachable as NAME%s or ID%s", computerSSHSuffix, computerSSHSuffix)
	ui.PrintInfo("Try: ssh C1%s", computerSSHSuffix)
	return nil
}

// includeComputerSSHConfig puts the include first in the person's own ssh
// configuration, following a symlink to it. The file is replaced whole or not
// at all.
func includeComputerSSHConfig(path string) error {
	mode := os.FileMode(0o600)
	if info, err := os.Lstat(path); err == nil {
		if path, err = filepath.EvalSymlinks(path); err != nil {
			return err
		}
		if info, err = os.Stat(path); err != nil {
			return err
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	current, err := os.ReadFile(path) // #nosec G304 -- always the caller's own ~/.ssh/config.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strings.Contains("\n"+string(current), "\n"+computerSSHInclude+"\n") {
		return nil
	}
	replacement, err := os.CreateTemp(filepath.Dir(path), ".config.revyl-*")
	if err != nil {
		return err
	}
	defer os.Remove(replacement.Name())
	_, err = replacement.WriteString(computerSSHInclude + "\n\n" + string(current))
	if err = errors.Join(err, replacement.Chmod(mode), replacement.Sync(), replacement.Close()); err != nil {
		return err
	}
	return os.Rename(replacement.Name(), path)
}

func runComputerSSHProxy(cmd *cobra.Command, args []string) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// Windows' own ssh runs ProxyCommand without a shell, which leaves the quotes on.
	host := strings.Trim(args[0], "'")
	directory, _ := cmd.Flags().GetString("state")
	if directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		directory = filepath.Join(home, ".revyl", "ssh")
	}
	state := computerlink.SSHState{Directory: directory}
	publicKey, err := state.PublicKey(ctx)
	if err != nil {
		return fmt.Errorf("couldn't prepare an SSH key in %s: %w", directory, err)
	}
	id, err := resolveComputerID(cmd, nil, strings.TrimSuffix(host, computerSSHSuffix))
	if err != nil {
		return err
	}
	client, err := computerClient(cmd)
	if err != nil {
		return err
	}
	connection, err := client.OpenComputerSSHConnection(ctx, id, publicKey)
	if err != nil {
		return err
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), computerConnectionCloseTimeout)
		defer cancel()
		_ = client.CloseComputerConnection(closing, id, connection.ConnectionId)
	}()
	link, err := computerlink.Accept(ctx, connection.ConnectUrl, connection.ConnectToken)
	if err != nil {
		return err
	}
	defer link.Close()
	if err := state.Trust(ctx, host, connection.HostKey); err != nil {
		return err
	}
	go tidyComputerSSHState(ctx, state)

	carried := make(chan error, 2)
	refused := make(chan error, 1)
	go func() {
		_, _ = io.Copy(link, os.Stdin)
		carried <- nil
	}()
	go func() {
		_, err := io.Copy(os.Stdout, link)
		if err == nil {
			err = io.EOF
		}
		carried <- err
	}()
	go renewComputerConnection(ctx, client, id, connection, refused)

	var ended error
	select {
	case <-ctx.Done():
		return nil
	case ended = <-refused:
	case ended = <-carried:
	}
	if ended == nil {
		return nil
	}
	reason := computerConnectionEndReason(ctx, client, id, connection, ended)
	if reason != "" && ctx.Err() == nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "\r\nrevyl: %s\r\n", reason)
	}
	return nil
}

func tidyComputerSSHState(ctx context.Context, state computerlink.SSHState) {
	ticker := time.NewTicker(computerSSHStateTidyEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = state.Tidy(ctx)
		}
	}
}

// renewComputerConnection renews until ctx ends or Revyl refuses. A renewal
// that fails otherwise is retried on the next beat; the relay ends a
// connection nobody renewed.
func renewComputerConnection(ctx context.Context, client *api.Client, id uuid.UUID, connection *api.ComputerSSHConnection, refused chan<- error) {
	ticker := time.NewTicker(time.Duration(connection.RenewAfterSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := client.RenewComputerConnection(ctx, id, connection.ConnectionId)
		var refusal *api.APIError
		if errors.As(err, &refusal) && computerAccessEnded(refusal) {
			refused <- refusal
			return
		}
	}
}

func computerAccessEnded(refusal *api.APIError) bool {
	switch refusal.Code {
	case "remote_access_not_enabled", "connection_ended", "forbidden", "unauthenticated", "inaccessible", "run_closed":
		return true
	}
	return refusal.StatusCode == 401 || refusal.StatusCode == 403
}

// computerConnectionEndReason says why a connection its user didn't close
// ended, or "" when ssh says it already.
func computerConnectionEndReason(ctx context.Context, client *api.Client, id uuid.UUID, connection *api.ComputerSSHConnection, ended error) string {
	ctx, cancel := context.WithTimeout(ctx, computerConnectionProbeTimeout)
	defer cancel()
	const again = "Connect again once it is back."
	detail, err := client.GetComputerRun(ctx, id)
	if err == nil {
		if detail.RestartingSince != nil {
			return "this computer is restarting, so the connection ended. " + again
		}
		if detail.State != nil && *detail.State != api.ComputerReportDetailStateActive {
			if detail.FailureReason != nil {
				return "the connection ended. " + computerFailureText(*detail.FailureReason, false)
			}
			return "this computer stopped, so the connection ended"
		}
	}
	var refusal *api.APIError
	if errors.As(ended, &refusal) && refusal.Code != "connection_ended" {
		return "your access to this computer ended, so the connection was closed"
	}
	if errors.As(err, &refusal) && computerAccessEnded(refusal) {
		return "your access to this computer ended, so the connection was closed"
	}
	bootTime, err := computerBootTime(ctx, client, id)
	switch {
	case errors.As(err, &refusal) && refusal.Code == "run_closed":
		return "this computer stopped, so the connection ended"
	case errors.As(err, &refusal) && refusal.Code == "computer_restarting":
		return "this computer is restarting, so the connection ended. " + again
	case err == nil && bootTime != connection.BootTime:
		return "this computer restarted, so the connection ended. Connect again"
	case errors.Is(ended, io.EOF):
		return ""
	}
	return "the connection to this computer dropped; what it was running may have stopped. Connect again"
}

func computerBootTime(ctx context.Context, client *api.Client, id uuid.UUID) (int, error) {
	timeoutMs := 5000
	command := api.ComputerCommandRequest{ComputerSessionId: id, RequestId: uuid.New()}
	if err := command.Command.FromComputerExec(api.ComputerExec{Argv: []string{"/usr/sbin/sysctl", "-n", "kern.boottime"}, TimeoutMs: &timeoutMs}); err != nil {
		return 0, err
	}
	response, err := client.SubmitComputerOperation(ctx, command)
	if err != nil {
		return 0, err
	}
	execution, err := api.InspectComputerExecution(*response)
	if err != nil {
		return 0, err
	}
	_, after, _ := strings.Cut(string(execution.Stdout), "sec = ")
	seconds, _, _ := strings.Cut(after, ",")
	return strconv.Atoi(seconds)
}
