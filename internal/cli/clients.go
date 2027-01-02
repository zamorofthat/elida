package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"elida/internal/config"
)

func runSetup(args []string, version string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	evaluation := fs.Bool("eval", false, "enable local control authentication and evaluation reporters")
	noStart := fs.Bool("no-start", false, "only configure keys, leaving the service alone")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		outln(stderr, "Usage: elida setup [--eval] [--no-start]")
		return 2
	}
	h, err := ResolveHome()
	if err == nil {
		bin, _ := stableBinPath()
		_, err = Init(h, InitOptions{Version: version, BinPath: bin})
	}
	if err != nil {
		outln(stderr, "elida setup: could not initialize the ELIDA home; run elida doctor")
		return 1
	}
	changed, err := setupClients(h, *evaluation)
	if err != nil {
		outf(stderr, "elida setup: %v\n", err)
		return 1
	}
	outln(stdout, "Named proxy keys configured for claude-code and codex. Other clients need proxy authentication.")
	if *evaluation {
		outln(stdout, "Local evaluation enabled. The dashboard and control API require the control key in config.yaml. Run elida eval --help.")
	}
	if *noStart {
		outln(stdout, "Run elida restart to load the configuration.")
	} else if changed {
		if code := runRestart(nil, version, stdout, stderr); code != 0 {
			return code
		}
	} else if !GetStatus(h, nil, version, localClient).Healthy {
		if code := runStart(nil, version, stdout, stderr); code != 0 {
			return code
		}
	}
	outln(stdout, "Launch your tool with elida run claude or elida run codex.")
	return 0
}

func localProxy(cfg *config.Config) error {
	if !config.IsLoopback(cfg.Listen) || cfg.TLS.Enabled {
		return errors.New("automatic client setup requires a local HTTP loopback proxy")
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || n == 0 {
		return errors.New("invalid proxy address")
	}
	for _, cidr := range cfg.Proxy.Auth.TrustedNetworks {
		_, network, parseErr := net.ParseCIDR(cidr)
		if parseErr != nil || network.Contains(net.ParseIP(host)) || (host == "localhost" && (network.Contains(net.IPv4(127, 0, 0, 1)) || network.Contains(net.IPv6loopback))) {
			return errors.New("the trusted network bypasses local key checks; remove loopback from proxy.auth.trusted_networks first")
		}
	}
	return nil
}

func namedKey(cfg *config.Config, name string) string {
	for _, k := range cfg.Proxy.Auth.Keys {
		if k.Name == name {
			return k.Key
		}
	}
	return ""
}

// Modify the unexpanded YAML tree. Serializing config.Load's result would
// write environment secrets and every built-in default into the user's file.
func childNode(parent *yaml.Node, key string, kind yaml.Kind) (*yaml.Node, error) {
	for i := 0; i < len(parent.Content); i += 2 {
		k, v := parent.Content[i], parent.Content[i+1]
		if k.Value == key {
			if v.Kind != kind {
				return nil, fmt.Errorf("cannot safely update %s in config.yaml", key)
			}
			return v, nil
		}
	}
	v := &yaml.Node{Kind: kind}
	parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, v)
	return v, nil
}

func setupClients(h Home, evaluation bool) (bool, error) {
	path := h.ConfigPath()
	root, err := os.OpenRoot(h.Dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	configName := filepath.Base(path)
	info, err := root.Lstat(configName)
	if err != nil || !info.Mode().IsRegular() {
		return false, errors.New("expected a regular config.yaml")
	}
	original, err := root.ReadFile(configName)
	if err != nil {
		return false, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return false, errors.New("check config.yaml with elida doctor")
	}
	if err = localProxy(cfg); err != nil {
		return false, err
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(original))
	if dec.Decode(&doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || dec.Decode(new(yaml.Node)) != io.EOF {
		return false, errors.New("expected one YAML configuration mapping")
	}
	proxy, err := childNode(doc.Content[0], "proxy", yaml.MappingNode)
	if err != nil {
		return false, err
	}
	auth, err := childNode(proxy, "auth", yaml.MappingNode)
	if err != nil {
		return false, err
	}
	enabled, err := childNode(auth, "enabled", yaml.ScalarNode)
	if err != nil {
		return false, err
	}
	changed := enabled.Value != "true"
	if err = enabled.Encode(true); err != nil {
		return false, err
	}
	keys, err := childNode(auth, "keys", yaml.SequenceNode)
	if err != nil {
		return false, err
	}
	for _, name := range []string{"claude-code", "codex"} {
		if existing := namedKey(cfg, name); existing != "" {
			if strings.Contains(existing, "${") || strings.ContainsAny(existing, "\r\n") {
				return false, fmt.Errorf("check the configured key reference for %s", name)
			}
			continue
		}
		key, keyErr := randomClientKey()
		if keyErr != nil {
			return false, keyErr
		}
		var node yaml.Node
		if err = node.Encode(config.ProxyAuthKey{Name: name, Key: key}); err != nil {
			return false, err
		}
		keys.Content = append(keys.Content, &node)
		changed = true
	}
	if evaluation {
		added, setupErr := setupEvaluators(doc.Content[0], cfg)
		if setupErr != nil {
			return false, setupErr
		}
		changed = changed || added
	}
	if !changed {
		if info.Mode().Perm()&0077 != 0 {
			return false, errors.New("protect existing keys with chmod 600 on config.yaml")
		}
		return false, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err = enc.Encode(&doc); err != nil {
		return false, err
	}
	if err = enc.Close(); err != nil {
		return false, err
	}
	// Validate a private sibling before replacing the active config.
	tmp, err := os.CreateTemp(h.Dir, ".setup-*.yaml")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, writeErr := tmp.Write(buf.Bytes())
	if err = tmp.Close(); err != nil {
		return false, err
	}
	if writeErr != nil {
		return false, writeErr
	}
	next, err := config.Load(tmp.Name())
	if err != nil || !next.Proxy.Auth.Enabled || namedKey(next, "claude-code") == "" || namedKey(next, "codex") == "" ||
		evaluation && (evalKey(next, "codex") == "" || evalKey(next, "claude-code") == "") {
		return false, errors.New("client configuration failed validation; original kept")
	}
	current, err := root.ReadFile(configName)
	if err != nil || !bytes.Equal(current, original) {
		return false, errors.New("configuration changed during setup; retry")
	}
	if err = root.Rename(filepath.Base(tmp.Name()), configName); err != nil {
		return false, err
	}
	return true, nil
}

func runClient(args []string, _ string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "claude" && args[0] != "codex") {
		outln(stderr, "Usage: elida run claude|codex [arguments...]")
		return 2
	}
	h, err := ResolveHome()
	if err != nil {
		outln(stderr, err)
		return 1
	}
	cfg, err := config.Load(h.ConfigPath())
	if err != nil {
		outln(stderr, "elida run: check config.yaml with elida doctor")
		return 1
	}
	cmd, err := clientCommand(cfg, args[0], args[1:])
	if err != nil {
		outf(stderr, "elida run: %v\n", err)
		return 1
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	if err = cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		outf(stderr, "elida run: cannot launch %s; check that it is installed and on PATH\n", args[0])
		return 1
	}
	return 0
}

func clientCommand(cfg *config.Config, tool string, args []string) (*exec.Cmd, error) {
	return evalClientCommand(context.Background(), cfg, tool, args, "")
}

func clientName(tool string) string {
	if tool == "claude" {
		return "claude-code"
	}
	return tool
}

func evalClientCommand(ctx context.Context, cfg *config.Config, tool string, args []string, execution string) (*exec.Cmd, error) {
	if execution != "" && !strings.EqualFold(cfg.Session.Header, "X-Session-ID") {
		return nil, errors.New("local evaluation requires session.header X-Session-ID")
	}
	key := namedKey(cfg, clientName(tool))
	if !cfg.Proxy.Auth.Enabled || key == "" || strings.Contains(key, "${") || strings.ContainsAny(key, "\r\n") {
		return nil, errors.New("no usable named key; run elida setup")
	}
	if err := localProxy(cfg); err != nil {
		return nil, err
	}
	base := "http://" + cfg.Listen
	env := evalEnv(cfg, false)
	switch tool {
	case "claude":
		var headers []string
		for _, line := range strings.Split(os.Getenv("ANTHROPIC_CUSTOM_HEADERS"), "\n") {
			header, _, _ := strings.Cut(line, ":")
			header = strings.TrimSpace(header)
			if line != "" && !strings.EqualFold(header, "X-Elida-API-Key") && (execution == "" || !strings.EqualFold(header, "X-Session-ID")) {
				headers = append(headers, line)
			}
		}
		headers = append(headers, "X-Elida-API-Key: "+key)
		if execution != "" {
			headers = append(headers, "X-Session-ID: "+execution)
		}
		env = append(env, "ANTHROPIC_BASE_URL="+base, "ANTHROPIC_CUSTOM_HEADERS="+strings.Join(headers, "\n"))
	case "codex":
		if os.Getenv("OPENAI_API_KEY") == "" {
			return nil, errors.New("set OPENAI_API_KEY to use the Codex API-key provider")
		}
		if execution == "" {
			execution = uuid.NewString()
		}
		env = append(env, "ELIDA_CODEX_PROXY_KEY="+key, "ELIDA_CODEX_SESSION_ID="+execution)
		args = append([]string{"-c", `model_provider="elida"`, "-c", fmt.Sprintf(`model_providers.elida={name="ELIDA",base_url=%q,wire_api="responses",env_key="OPENAI_API_KEY",env_http_headers={"X-Elida-API-Key"="ELIDA_CODEX_PROXY_KEY","X-Session-ID"="ELIDA_CODEX_SESSION_ID"}}`, base+"/v1")}, args...)
	default:
		return nil, errors.New("unknown client")
	}
	cmd := exec.CommandContext(ctx, tool, args...) // #nosec G204 -- only the two fixed client names above
	cmd.Env = env
	return cmd, nil
}
