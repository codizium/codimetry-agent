// codimetry-agent: enrolls a server with Codimetry, sends heartbeats, keeps the Grafana Alloy
// configuration in sync, and rotates its credential when asked (blueprint 05).
// It never collects metrics itself and never executes commands received from the server.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "0.1.0"

type Config struct {
	URL               string
	HeartbeatInterval time.Duration
	AlloyConfig       string
	CredentialFile    string
	StateFile         string
}

type State struct {
	AgentID       string `json:"agent_id"`
	ServerID      string `json:"server_id"`
	ConfigVersion int    `json:"config_version"`
	ConfigETag    string `json:"config_etag"`
}

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	// Needs no config: must work before enrollment and while troubleshooting.
	if cmd == "version" || cmd == "--version" || cmd == "-v" {
		fmt.Println(version)
		return
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/codimetry/agent.yaml", "agent config file")
	token := fs.String("token", "", "enrollment token (cme_...)")
	replace := fs.Bool("replace", false, "replace an existing agent for this server")
	_ = fs.Parse(os.Args[2:])

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	c := &client{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}

	switch cmd {
	case "enroll":
		if *token == "" {
			log.Fatal("--token is required")
		}
		if err := c.enroll(*token, *replace); err != nil {
			log.Fatalf("enroll: %v", err)
		}
		if err := c.syncConfig(false); err != nil {
			log.Fatalf("initial config: %v", err)
		}
		log.Println("enrolled")
	case "run":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		c.run(ctx)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: codimetry-agent enroll|run|version [--config FILE] [--token cme_...] [--replace]")
	os.Exit(2)
}

// loadConfig reads the small "key: value" file written by install.sh.
func loadConfig(path string) (Config, error) {
	cfg := Config{
		HeartbeatInterval: 30 * time.Second,
		AlloyConfig:       "/etc/alloy/config.alloy",
		CredentialFile:    "/etc/codimetry/credential",
		StateFile:         "/etc/codimetry/state.json",
	}
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "url":
			cfg.URL = strings.TrimRight(v, "/")
		case "heartbeat_interval":
			if d, err := time.ParseDuration(v); err == nil && d >= 5*time.Second {
				cfg.HeartbeatInterval = d
			}
		case "alloy_config":
			cfg.AlloyConfig = v
		case "credential_file":
			cfg.CredentialFile = v
		case "state_file":
			cfg.StateFile = v
		}
	}
	if cfg.URL == "" {
		return cfg, errors.New("url is not set")
	}
	return cfg, sc.Err()
}

type client struct {
	cfg  Config
	http *http.Client
}

type apiError struct {
	Status int
	Detail string
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Detail) }

func (c *client) do(method, path, bearer string, body any, out any, headers map[string]string) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.cfg.URL+"/api/v1"+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "codimetry-agent/"+version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	if resp.StatusCode >= 300 {
		var p struct {
			Detail string `json:"detail"`
			Title  string `json:"title"`
		}
		_ = json.Unmarshal(data, &p)
		msg := p.Detail
		if msg == "" {
			msg = p.Title
		}
		return resp, &apiError{Status: resp.StatusCode, Detail: msg}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return resp, fmt.Errorf("decode response: %w", err)
		}
	}
	return resp, nil
}

func (c *client) credential() (string, error) {
	b, err := os.ReadFile(c.cfg.CredentialFile)
	return strings.TrimSpace(string(b)), err
}

func (c *client) writeCredential(cred string) error {
	return writeAtomic(c.cfg.CredentialFile, []byte(cred+"\n"), 0o640)
}

func (c *client) loadState() State {
	var s State
	if b, err := os.ReadFile(c.cfg.StateFile); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (c *client) saveState(s State) {
	b, _ := json.MarshalIndent(s, "", "  ")
	_ = writeAtomic(c.cfg.StateFile, b, 0o640)
}

func (c *client) enroll(token string, replace bool) error {
	facts := hostFacts()
	facts["replace"] = replace
	var out struct {
		AgentID    string `json:"agent_id"`
		ServerID   string `json:"server_id"`
		Credential string `json:"credential"`
	}
	if _, err := c.do("POST", "/agents/enroll", token, facts, &out, nil); err != nil {
		return err
	}
	if err := c.writeCredential(out.Credential); err != nil {
		return fmt.Errorf("write credential: %w", err)
	}
	c.saveState(State{AgentID: out.AgentID, ServerID: out.ServerID})
	return nil
}

// syncConfig fetches the rendered Alloy config, validates it, swaps it in, and restarts Alloy.
// On failure to start, the previous config is restored (blueprint 05, agent behaviour).
func (c *client) syncConfig(restart bool) error {
	cred, err := c.credential()
	if err != nil {
		return err
	}
	st := c.loadState()
	var out struct {
		ConfigVersion int    `json:"config_version"`
		AlloyConfig   string `json:"alloy_config"`
	}
	headers := map[string]string{}
	if st.ConfigETag != "" {
		headers["If-None-Match"] = st.ConfigETag
	}
	resp, err := c.do("GET", "/agents/config", cred, nil, &out, headers)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}

	prev, _ := os.ReadFile(c.cfg.AlloyConfig)
	if err := writeAtomic(c.cfg.AlloyConfig, []byte(out.AlloyConfig), 0o644); err != nil {
		return err
	}
	if alloy, err := exec.LookPath("alloy"); err == nil {
		if err := exec.Command(alloy, "fmt", c.cfg.AlloyConfig).Run(); err != nil {
			_ = writeAtomic(c.cfg.AlloyConfig, prev, 0o644)
			c.event("config.rejected", "alloy fmt failed: "+err.Error())
			return fmt.Errorf("rendered config failed validation: %w", err)
		}
	}
	if restart {
		if err := restartAlloy(); err != nil {
			_ = writeAtomic(c.cfg.AlloyConfig, prev, 0o644)
			_ = restartAlloy()
			c.event("config.rollback", err.Error())
			return err
		}
		c.event("config.applied", fmt.Sprintf("config_version %d", out.ConfigVersion))
	}
	st.ConfigVersion = out.ConfigVersion
	st.ConfigETag = resp.Header.Get("ETag")
	c.saveState(st)
	return nil
}

func restartAlloy() error {
	if err := exec.Command("systemctl", "restart", "alloy").Run(); err != nil {
		return fmt.Errorf("restart alloy: %w", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if exec.Command("systemctl", "is-active", "--quiet", "alloy").Run() == nil {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return errors.New("alloy did not become active within 30s")
}

func alloyRunning() bool {
	return exec.Command("systemctl", "is-active", "--quiet", "alloy").Run() == nil
}

func (c *client) heartbeat(started time.Time) (cfgVersion int, rotate bool, err error) {
	cred, err := c.credential()
	if err != nil {
		return 0, false, err
	}
	st := c.loadState()
	body := map[string]any{
		"agent_version":  version,
		"alloy":          map[string]any{"running": alloyRunning()},
		"config_version": st.ConfigVersion,
		"uptime_seconds": hostUptime(),
	}
	var out struct {
		ConfigVersion    int  `json:"config_version"`
		RotateCredential bool `json:"rotate_credential"`
	}
	_, err = c.do("POST", "/agents/heartbeat", cred, body, &out, nil)
	return out.ConfigVersion, out.RotateCredential, err
}

func (c *client) rotate() error {
	cred, err := c.credential()
	if err != nil {
		return err
	}
	var out struct {
		Credential string `json:"credential"`
	}
	if _, err := c.do("POST", "/agents/credentials/rotate", cred, map[string]any{}, &out, nil); err != nil {
		return err
	}
	if err := c.writeCredential(out.Credential); err != nil {
		return err
	}
	// Alloy reads bearer_token_file on each request; a restart makes the switch immediate.
	_ = restartAlloy()
	c.event("credential.rotated", "")
	return nil
}

func (c *client) event(typ, msg string) {
	cred, err := c.credential()
	if err != nil {
		return
	}
	body := map[string]any{"events": []map[string]any{{"type": typ, "at": time.Now().UTC().Format(time.RFC3339), "message": msg}}}
	_, _ = c.do("POST", "/agents/events", cred, body, nil, nil)
}

func (c *client) run(ctx context.Context) {
	started := time.Now()
	log.Printf("codimetry-agent %s starting (url=%s, interval=%s)", version, c.cfg.URL, c.cfg.HeartbeatInterval)
	c.event("agent.started", version)
	if err := c.syncConfig(true); err != nil {
		log.Printf("config sync: %v", err)
	}

	backoff := c.cfg.HeartbeatInterval
	for {
		wait := c.cfg.HeartbeatInterval
		cfgVersion, rotate, err := c.heartbeat(started)
		var ae *apiError
		switch {
		case errors.As(err, &ae) && ae.Status == http.StatusUnauthorized:
			log.Printf("heartbeat rejected: credential revoked or invalid. Re-enroll this server in Codimetry.")
			wait = 5 * time.Minute
		case err != nil:
			log.Printf("heartbeat failed: %v", err)
			backoff = min(backoff*2, 5*time.Minute)
			wait = backoff
		default:
			backoff = c.cfg.HeartbeatInterval
			if rotate {
				if err := c.rotate(); err != nil {
					log.Printf("rotate credential: %v", err)
				}
			}
			if cfgVersion > c.loadState().ConfigVersion {
				if err := c.syncConfig(true); err != nil {
					log.Printf("config sync: %v", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			c.event("agent.stopped", "")
			return
		case <-time.After(wait):
		}
	}
}

func hostFacts() map[string]any {
	f := map[string]any{
		"agent_version": version,
		"arch":          runtime.GOARCH,
		"cpu_cores":     runtime.NumCPU(),
	}
	if h, err := os.Hostname(); err == nil {
		f["hostname"] = h
	}
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			v = strings.Trim(v, `"`)
			switch k {
			case "NAME":
				f["os"] = v
			case "VERSION_ID":
				f["os_version"] = v
			}
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		f["kernel"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/etc/machine-id"); err == nil {
		f["machine_id"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						f["memory_bytes"] = kb * 1024
					}
				}
			}
		}
	}
	if out, err := exec.Command("alloy", "--version").Output(); err == nil {
		if fields := strings.Fields(string(out)); len(fields) >= 3 {
			f["alloy_version"] = strings.TrimPrefix(fields[2], "v")
		}
	}
	var ips []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
				ips = append(ips, ipn.IP.String())
			}
		}
	}
	f["ip_addresses"] = ips
	return f
}

func hostUptime() int64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return int64(v)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
