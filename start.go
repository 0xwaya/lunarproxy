package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func cmdStart(args []string) error {
	cfg, _, err := loadConfig()
	if err != nil {
		return err
	}
	if len(args) > 0 {
		return errors.New("start takes no arguments")
	}
	if cfg.Transport == "" {
		return errors.New("no transport configured; run lunarproxy config --transport tor|shadenet|direct")
	}
	if cfg.ZKAPIConfigDir == "" {
		return errors.New("no zkapi profile configured; run lunarproxy config --zkapi-config-dir DIR")
	}
	bin, err := cfg.zkapiBinary()
	if err != nil {
		return err
	}
	// One env for all children below. It carries the configured testnet
	// password (OA_ZKAPI_TESTNET_PASSWORD) for the zkapi children; the shadenet
	// proxy and apply children ignore the variable.
	env, err := cfg.zkapiEnv()
	if err != nil {
		return err
	}

	zkAddr := fmt.Sprintf("127.0.0.1:%d", cfg.zkapiPort())

	// The models cache is accessed from process start, not from the first
	// client request: load the persisted snapshot (served even while the
	// daemon warms) and begin fetching in the background. The daemon may not
	// be up yet — shadenet admission and the companion's startup take a
	// while — so a failed attempt retries every 30s until the cache holds a
	// fresh list; by the time the API binds, /v1/models already answers
	// from cache.
	mc := &modelCache{zkURL: "http://" + zkAddr, path: modelsCachePath()}
	mc.loadPersisted()
	mc.kick()

	// The shutdown handler goes in FIRST: Ctrl-C at any phase — proxy
	// bootstrap, daemon readiness, setup prompts, the supervision loop —
	// must stop the children, not orphan them.
	installSignalHandler(handleShutdownSignal)

	// 1. Transport.
	var transportChild *supervisedChild
	switch cfg.Transport {
	case "direct":
		fmt.Println("transport: direct HTTPS (no proxy)")
	case "tor":
		if !tcpReachable(cfg.TorAddr) {
			return fmt.Errorf("tor is not reachable at %s; start your system Tor daemon (lunarproxy does not manage it), or switch transport", cfg.TorAddr)
		}
		fmt.Printf("transport: tor at %s (system daemon; reachable)\n", cfg.TorAddr)
	case "shadenet":
		if tcpReachable(cfg.ShadenetAddr) {
			fmt.Printf("transport: shadenet at %s (reusing the running proxy)\n", cfg.ShadenetAddr)
		} else {
			snBin, err := cfg.shadenetBinary()
			if err != nil {
				return err
			}
			dir := cfg.ShadenetDir
			if dir == "" {
				home, e := os.UserHomeDir()
				if e != nil {
					return e
				}
				dir = filepath.Join(home, ".config", "shadenet")
			}
			configPath := filepath.Join(dir, "config.toml")
			if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("shadenet state not found at %s; run lunarproxy deposit shadenet first", configPath)
			}
			argv := []string{snBin, "--config", configPath, "proxy"}
			transportChild, err = startChild("shadenet", argv, env, "")
			if err != nil {
				return err
			}
			registerChild(transportChild)
			fmt.Printf("transport: started shadenet proxy (%s) for %s\n", filepath.Base(snBin), cfg.ShadenetAddr)
			token, tokErr := cfg.resolveToken("")
			if tokErr != nil || token == "" {
				stopAll(transportChild, nil)
				return errors.New("shadenet transport needs a token; run lunarproxy config --shadenet-token @FILE")
			}
			fmt.Println("transport: connecting to shadenet (waiting for tunnel admission)…")
			if err := waitProxyReady(transportChild, cfg.ShadenetAddr, token); err != nil {
				stopAll(transportChild, nil)
				return err
			}
			fmt.Printf("transport: shadenet connected (%s)\n", cfg.ShadenetAddr)
		}
	default:
		return fmt.Errorf("unknown transport %q", cfg.Transport)
	}

	// 2. Apply the transport and rewriter settings to the zkapi profile.
	relayArgs := []string{}
	switch cfg.Transport {
	case "tor":
		relayArgs = append(relayArgs, "--relay-url", "tor://"+cfg.TorAddr)
	case "shadenet":
		relayArgs = append(relayArgs, "--relay-url", "shadenet://"+cfg.ShadenetAddr)
		token, err := cfg.resolveToken("")
		if err != nil {
			return err
		}
		if token == "" {
			return errors.New("shadenet transport needs a token; run lunarproxy config --shadenet-token @FILE")
		}
		relayArgs = append(relayArgs, "--shadenet-token", token)
	case "direct":
		relayArgs = append(relayArgs, "--relay-url=")
	}
	// With a rewriter configured, the daemon's rewrite calls are routed
	// through lunarproxy's loopback passthrough so each rewrite is a reported
	// stage; the real endpoint still does the work.
	relayArgs, hasRewriter, err := serveRewriterPassthrough(cfg, relayArgs)
	if err != nil {
		return err
	}
	if len(relayArgs) > 0 {
		apply := exec.Command(bin, append([]string{"--config-dir", cfg.ZKAPIConfigDir, "config"}, relayArgs...)...)
		apply.Env = env
		var out bytes.Buffer
		apply.Stdout = &out
		apply.Stderr = &out
		if err := apply.Run(); err != nil {
			return fmt.Errorf("applying settings to the zkapi profile failed: %w%s", err, tailNote(splitLines(out.String())))
		}
		fmt.Println("zkapi profile updated (transport" + rewriteNote(cfg) + ")")
	}

	// 3. zkapi daemon: reuse a running one, otherwise start and wait for
	// readiness (printing deposit banners if the balance is short; running
	// the interactive setup once if the profile needs it).
	var zkChild *supervisedChild
	if tcpReachable(zkAddr) {
		fmt.Printf("zkapi: reusing the running daemon at %s\n", zkAddr)
	} else {
		zkChild, err = startZKAPIDaemon(bin, cfg, env, zkAddr)
		if err != nil {
			stopAll(nil, transportChild)
			return err
		}
	}

	// 4. lunarproxy's own OpenAI-compatible API.
	stopAPI, err := serveAPI(cfg.Listen, zkAddr, cfg.APIKey, mc, hasRewriter)
	if err != nil {
		stopAll(zkChild, transportChild)
		return err
	}
	registerAPIStop(stopAPI)
	fmt.Printf("lunarproxy: OpenAI-compatible API on http://%s/v1 (Ctrl-C stops everything; a second Ctrl-C force-quits)\n", cfg.Listen)

	// 5. Supervise until interrupted. A crashed child restarts up to three
	// times with a short backoff; then lunarproxy exits fail-closed. The
	// signal handler (installed above) terminates the process directly.
	restarts := map[string]int{}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if zkChild != nil && !tcpReachable(zkAddr) {
				select {
				case err := <-zkChild.Done:
					if err != nil && restarts["zkapi"] < 8 {
						restarts["zkapi"]++
						fmt.Printf("lunarproxy: zkapi daemon exited (%v); restarting (%d/8)%s\n", err, restarts["zkapi"], tailNote(zkChild.tail.snapshot()))
						time.Sleep(time.Duration(restarts["zkapi"]) * time.Second)
						if zkChild, err = startChild("zkapi", zkChild.cmd.Args, env, ""); err != nil {
							return fmt.Errorf("zkapi restart failed: %w", err)
						}
						registerChild(zkChild)
						continue
					}
					stopAll(zkChild, transportChild)
					return fmt.Errorf("zkapi daemon exited; stopping (rerun lunarproxy start)")
				default:
				}
			}
			if transportChild != nil && !tcpReachable(cfg.ShadenetAddr) {
				select {
				case err := <-transportChild.Done:
					if err != nil && restarts["shadenet"] < 8 {
						restarts["shadenet"]++
						fmt.Printf("lunarproxy: shadenet proxy exited (%v); restarting (%d/8)%s\n", err, restarts["shadenet"], tailNote(transportChild.tail.snapshot()))
						time.Sleep(time.Duration(restarts["shadenet"]) * time.Second)
						if transportChild, err = startChild("shadenet", transportChild.cmd.Args, env, ""); err != nil {
							return fmt.Errorf("shadenet restart failed: %w", err)
						}
						registerChild(transportChild)
						continue
					}
					stopAll(zkChild, transportChild)
					return fmt.Errorf("shadenet proxy exited; stopping (rerun lunarproxy start)")
				default:
				}
			}
		}
	}
}

// waitProxyReady waits until the spawned shadenet proxy can serve tunnels.
// The proxy prints a one-shot "ready" line, but a transient RPC failure
// during the startup admission check can leave it in a recoverable
// "not_admitted" state — so after the line (or its absence) the live
// GET /_shadenet/status endpoint is polled for state=="ready".
func waitProxyReady(child *supervisedChild, addr, token string) error {
	statusURL := "http://" + addr + "/_shadenet/status"
	deadline := time.After(10 * time.Minute)
	check := time.NewTicker(10 * time.Second)
	defer check.Stop()
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				continue
			}
			if strings.HasPrefix(strings.TrimRight(line, "\r"), "ready") {
				return nil
			}
		case err := <-child.Done:
			info := &DepositInfo{}
			ready := false
			drainLines("shadenet proxy", child, info, &ready)
			return fmt.Errorf("shadenet proxy exited during startup: %v", err)
		case <-deadline:
			return errors.New("shadenet proxy not ready within 10m (Arti bootstrap, canopy verification or the member-set RPCs keep failing; rerun lunarproxy start)")
		case <-check.C:
			if proxyStatusReady(statusURL, token) {
				return nil
			}
		}
	}
}

// proxyStatusReady queries the proxy's status endpoint (token-authenticated,
// like a CONNECT); false on any error (the endpoint appearing late is fine —
// the caller polls).
func proxyStatusReady(statusURL, token string) bool {
	req, err := http.NewRequest(http.MethodGet, statusURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("shadenet:"+token)))
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var status struct {
		State string `json:"state"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&status) != nil {
		return false
	}
	return status.State == "ready"
}

func rewriteNote(cfg *Config) string {
	if cfg.RewriterURL != "" {
		return " + rewriter"
	}
	return ""
}

// startZKAPIDaemon starts `serve` and waits for readiness. When the profile
// has never been set up and stdin is a terminal, the daemon's interactive
// `config --setup` flow runs once and the readiness wait retries. From a
// non-TTY context the caller gets a pointer to `lunarproxy deposit zkapi`.
func startZKAPIDaemon(bin string, cfg *Config, env []string, zkAddr string) (*supervisedChild, error) {
	argv := []string{bin, "--config-dir", cfg.ZKAPIConfigDir, "serve"}
	for attempt := 0; ; attempt++ {
		child, err := startChild("zkapi", argv, env, "")
		if err != nil {
			return nil, err
		}
		registerChild(child)
		fmt.Printf("zkapi: starting serve; waiting for readiness (a short balance prints the deposit address here)\n")
		info := &DepositInfo{}
		ready := false
		err = waitReadyLines(child, info, &ready, zkAddr)
		if err == nil {
			if info.Balance != "" {
				fmt.Printf("zkapi: daemon ready (private balance %s)\n", info.Balance)
			} else {
				fmt.Println("zkapi: daemon ready")
			}
			return child, nil
		}
		// The daemon process is gone (waitReadyLines saw its exit); give any
		// lingering process-group member (a companion) a moment to notice
		// the group SIGINT. Note child.Done was consumed by waitReadyLines.
		child.signal(syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
		if errors.Is(err, errSetupNeeded) {
			if attempt == 0 && stdinIsTTY() {
				fmt.Println("lunarproxy: the zkapi profile needs interactive setup; running it (answer the prompts)")
				if serr := runInteractive(bin, []string{"--config-dir", cfg.ZKAPIConfigDir, "config", "--setup"}, env); serr != nil {
					return nil, fmt.Errorf("zkapi setup exited: %w", serr)
				}
				continue
			}
			return nil, errors.New("the zkapi profile needs interactive setup; run lunarproxy deposit zkapi in a terminal (resumable)")
		}
		return nil, err
	}
}

// waitReadyLines drains child output until the API port accepts (readiness)
// or an exit/deadline. Deposit banners print as they are parsed.
func waitReadyLines(child *supervisedChild, info *DepositInfo, ready *bool, zkAddr string) error {
	portCh := make(chan error, 1)
	go func() { portCh <- waitForPort(zkAddr, 15*time.Minute) }()
	setupNeeded := false
	var tail []string // last lines, shown in the exit error when not verbose
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				continue
			}
			tail = append(tail, line)
			if len(tail) > 6 {
				tail = tail[1:]
			}
			if strings.Contains(line, setupMarker) {
				setupNeeded = true
			}
			if _, update := scanFundingLine(line, info, ready); update {
				printDepositBanner("zkapi", *info)
			}
		case err := <-child.Done:
			child.Done = nil
			drainLines("zkapi", child, info, ready)
			if err != nil {
				if setupNeeded {
					return fmt.Errorf("%w (zkapi exited: %v)%s", errSetupNeeded, err, tailNote(tail))
				}
				return fmt.Errorf("zkapi exited during startup: %w%s (the funding flow is resumable; rerun lunarproxy start)", err, tailNote(tail))
			}
			if setupNeeded {
				return fmt.Errorf("%w (zkapi exited)", errSetupNeeded)
			}
			return errors.New("zkapi exited during startup; rerun lunarproxy start")
		case err := <-portCh:
			if err != nil {
				return err
			}
			return nil
		}
	}
}

func stopAll(children ...*supervisedChild) {
	for _, c := range children {
		if c == nil {
			continue
		}
		c.signal(syscall.SIGINT)
	}
	deadline := time.After(12 * time.Second)
	for _, c := range children {
		if c == nil {
			continue
		}
		select {
		case <-c.Done:
			// The child exited, but sweep its group anyway: helpers that
			// inherited SIGINT=ignore (bash background jobs) would survive.
			c.signal(syscall.SIGKILL)
		case <-deadline:
			c.signal(syscall.SIGKILL)
		}
	}
}

var _ = strings.TrimSpace
