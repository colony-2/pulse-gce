package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type flagSpec struct {
	name, short, kind, initial, help string
	aliases                          []string
}

func option(name, short, kind, initial, help string, aliases ...string) flagSpec {
	return flagSpec{name, short, kind, initial, help, aliases}
}

var shared = []flagSpec{
	option("config", "f", "path", "", "provider JSON settings file"),
	option("owner", "o", "text", "", "provider owner"),
	option("state-dir", "s", "path", "", "private owner directory", "vm-home"),
	option("backend", "b", "enum", "gce", "assert GCE backend"),
	option("mode", "m", "enum", "outbound", "reverse provider mode"),
	option("collector", "a", "address", "", "reverse collector address", "outbound"),
	option("name", "n", "text", "", "collector identity (defaults to owner)"),
	option("reverse-auth", "", "enum", "mtls", "reverse authentication: mtls or mutual-key"),
	option("reverse-transport", "", "enum", "tls", "reverse transport (only tls)"),
	option("tls-ca", "", "path", "", "collector CA file", "ca"),
	option("tls-cert", "", "path", "", "collector client certificate", "cert"),
	option("tls-key", "", "path", "", "collector client key", "key"),
	option("tls-server-name", "", "dns", "", "collector TLS server name", "server-name"),
	option("shared-key-file", "", "path", "", "mutual-key secret file"),
	option("shared-key-env", "", "text", "", "mutual-key environment variable name"),
	option("rpc-concurrency", "", "int", "4", "maximum concurrent reverse RPCs"),
	option("max-message-bytes", "", "int", "0", "reverse message limit (0 uses the SDK default)"),
	option("startup-timeout", "", "duration", "30s", "reverse startup timeout"),
	option("shutdown-timeout", "", "duration", "5s", "reverse shutdown timeout"),
	option("poll-interval", "", "duration", "2s", "provider and follow polling interval"),
	option("reconnect-initial-delay", "", "duration", "1s", "first reverse reconnect delay"),
	option("reconnect-max-delay", "", "duration", "5m", "maximum reverse reconnect delay"),
	option("reconnect-reset-after", "", "duration", "1m", "reset delay after a healthy session (0 disables)"),
	option("reconnect-attempts", "", "int", "0", "deprecated no-op; retries continue until stopped"),
	option("linux-capacity", "l", "int", "1", "maximum combined Linux workers"),
	option("total-capacity", "c", "int", "", "optional combined worker cap"),
	option("project", "", "text", "", "GCE project ID"),
	option("project-number", "", "text", "", "GCE project number for guest identity"),
	option("image-project", "", "text", "", "dedicated image project; enables cloud-backed mode"),
	option("image-project-number", "", "text", "", "reviewed dedicated image project number"),
	option("serial-view", "", "text", "", "full restricted Cloud Logging serial view name"),
	option("preemption-view", "", "text", "", "full restricted Cloud Logging preemption view name"),
	option("zone", "", "text", "", "GCE zone"),
	option("subnet", "", "text", "", "GCE subnet resource path"),
	option("guest-account", "", "text", "", "unprivileged guest service account email"),
	option("guest-endpoint", "", "text", "", "private HTTPS guest endpoint"),
	option("guest-bind", "", "address", "", "private HTTPS bind address"),
	option("guest-cert", "", "path", "", "guest endpoint TLS certificate"),
	option("guest-key", "", "path", "", "guest endpoint TLS key"),
	option("log-directory", "", "path", "", "private owner archive directory"),
	option("log-max-age", "", "duration", "72h", "minimum completed-log age before expiry"),
	option("log-max-bytes", "", "int64", "1073741824", "logical owner archive budget"),
	option("log-compress", "", "bool", "true", "compress stored records"),
}
var maintenance = []flagSpec{
	option("c2j-version", "", "text", "bundled", "c2j selector: bundled, main, latest, version or commit"),
	option("timeout", "", "duration", "2h", "whole preparation timeout"),
	option("bootstrap-timeout", "", "duration", "45m", "maximum time per preparation guest"),
	option("progress", "", "enum", "auto", "maintenance progress: auto, interactive or linear"),
	option("guest-arm64", "", "path", "", "trusted Linux ARM64 guest supervisor binary"),
	option("guest-amd64", "", "path", "", "trusted Linux AMD64 guest supervisor binary"),
	option("build-account", "", "text", "", "separate image build guest service account"),
	option("prepare-endpoint", "", "text", "", "separate private build endpoint (defaults to guest-endpoint)"),
	option("prepare-bind", "", "address", "", "separate private build listen address (defaults to guest-bind)"),
	option("authorize-image-preparation", "", "bool", "false", "assert separate operator authorization for native build VMs"),
}
var (
	jsonFlag  = option("json", "j", "bool", "false", "write JSON")
	listFlags = []flagSpec{option("tenant", "", "text", "", "filter by exact tenant ID"), option("job", "", "text", "", "filter by exact job ID"), option("since", "", "text", "", "RFC3339 timestamp or duration ago"), option("limit", "", "int", "100", "maximum entries (0 means all)")}
	logFlags  = []flagSpec{option("launch-id", "i", "text", "", "launch ID"), option("follow", "F", "bool", "false", "wait for committed records"), option("offset", "", "int64", "0", "raw worker-byte offset"), option("stream", "", "enum", "", "raw stream: all, stdout, stderr"), jsonFlag}
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type input struct {
	spec     flagSpec
	explicit []string
	base     string
}

func (value *input) Set(text string) error {
	normalized, err := normalize(value.spec, text, value.base)
	if err != nil {
		return err
	}
	value.explicit = append(value.explicit, normalized)
	return nil
}
func (value *input) String() string {
	if len(value.explicit) > 0 {
		return value.explicit[len(value.explicit)-1]
	}
	return value.spec.initial
}
func (value *input) Type() string { return value.spec.kind }

func addFlags(command *cobra.Command, persistent bool, specs []flagSpec, base string, inputs map[string][]*input) {
	flags := command.Flags()
	if persistent {
		flags = command.PersistentFlags()
	}
	for _, spec := range specs {
		for index, name := range append([]string{spec.name}, spec.aliases...) {
			value := &input{spec: spec, base: base}
			inputs[spec.name] = append(inputs[spec.name], value)
			short := spec.short
			if index > 0 {
				short = ""
			}
			flags.VarP(value, name, short, spec.help)
			if spec.kind == "bool" {
				flags.Lookup(name).NoOptDefVal = "true"
			}
			if index > 0 {
				flags.Lookup(name).Usage = "alias for --" + spec.name
			}
		}
	}
}

func normalize(spec flagSpec, raw, base string) (string, error) {
	raw = strings.TrimSpace(raw)
	invalid := func() (string, error) { return "", fmt.Errorf("invalid %s", spec.name) }
	switch spec.kind {
	case "path":
		if raw != "" && !filepath.IsAbs(raw) {
			raw = filepath.Join(base, raw)
		}
		if raw != "" {
			raw = filepath.Clean(raw)
		}
	case "dns":
		raw = strings.ToLower(strings.TrimSuffix(raw, "."))
	case "address":
		if raw != "" {
			host, portRaw, err := net.SplitHostPort(raw)
			if err != nil {
				return invalid()
			}
			port, err := strconv.ParseUint(portRaw, 10, 16)
			if err != nil || port == 0 {
				return invalid()
			}
			host = strings.ToLower(strings.TrimSuffix(host, "."))
			if ip := net.ParseIP(host); ip != nil {
				host = ip.String()
			}
			raw = net.JoinHostPort(host, strconv.FormatUint(port, 10))
		}
	case "enum":
		raw = strings.ToLower(raw)
	case "bool":
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return invalid()
		}
		raw = strconv.FormatBool(value)
	case "int", "int64":
		bits := 64
		if spec.kind == "int" {
			bits = strconv.IntSize
		}
		value, err := strconv.ParseInt(raw, 10, bits)
		if err != nil {
			return invalid()
		}
		raw = strconv.FormatInt(value, 10)
	case "duration":
		value, err := time.ParseDuration(raw)
		if err != nil {
			return invalid()
		}
		raw = value.String()
	}
	return raw, nil
}

type settings map[string]string

func (values settings) integer(name string) int { value, _ := strconv.Atoi(values[name]); return value }
func (values settings) int64(name string) int64 {
	value, _ := strconv.ParseInt(values[name], 10, 64)
	return value
}
func (values settings) duration(name string) time.Duration {
	value, _ := time.ParseDuration(values[name])
	return value
}
func (values settings) boolean(name string) bool { return values[name] == "true" }

func explicit(inputs map[string][]*input) (settings, error) {
	tier := settings{}
	for key, entries := range inputs {
		for _, entry := range entries {
			for _, value := range entry.explicit {
				if err := addSetting(tier, key, value); err != nil {
					return nil, err
				}
			}
		}
	}
	return tier, nil
}
func addSetting(tier settings, key, value string) error {
	if prior, found := tier[key]; found && prior != value {
		return fmt.Errorf("conflicting values for %s in the same settings tier", key)
	}
	tier[key] = value
	return nil
}

func settingSpecs() map[string]flagSpec {
	known := map[string]flagSpec{}
	for _, spec := range append(append([]flagSpec{}, shared...), maintenance...) {
		if spec.name == "config" || spec.name == "authorize-image-preparation" {
			continue
		}
		known[spec.name] = spec
		for _, alias := range spec.aliases {
			known[alias] = spec
		}
	}
	return known
}

func readSettings(path string, required bool) (settings, error) {
	file, err := os.Open(path)
	if !required && errors.Is(err, os.ErrNotExist) {
		return settings{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 || stat.Size() > 1<<20 {
		return nil, errors.New("provider config must be a private regular JSON file under 1 MiB")
	}
	return decodeSettings(json.NewDecoder(io.LimitReader(file, 1<<20)), filepath.Dir(path))
}

func decodeSettings(decoder *json.Decoder, base string) (settings, error) {
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, errors.New("invalid provider config JSON object")
	}
	known := settingSpecs()
	tier := settings{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, errors.New("invalid provider config key")
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("invalid provider config key")
		}
		spec, ok := known[key]
		if !ok {
			return nil, fmt.Errorf("unsupported provider setting %s", key)
		}
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			return nil, fmt.Errorf("invalid saved %s", key)
		}
		var value string
		if len(raw) > 0 && raw[0] == '"' {
			if json.Unmarshal(raw, &value) != nil {
				return nil, fmt.Errorf("invalid saved %s", key)
			}
		} else {
			if spec.kind != "int" && spec.kind != "int64" && spec.kind != "bool" {
				return nil, fmt.Errorf("invalid saved %s", key)
			}
			value = string(raw)
		}
		value, err = normalize(spec, value, base)
		if err != nil {
			return nil, err
		}
		if err := addSetting(tier, spec.name, value); err != nil {
			return nil, err
		}
	}
	if _, err := decoder.Token(); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return nil, errors.New("invalid trailing provider config content")
	}
	delete(tier, "reconnect-attempts")
	return tier, nil
}

func fromCatalog(raw map[string]json.RawMessage, base string) (settings, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return decodeSettings(json.NewDecoder(bytes.NewReader(data)), base)
}

func (values settings) saved() map[string]json.RawMessage {
	output := map[string]json.RawMessage{}
	for key, value := range values {
		if key == "reconnect-attempts" || key == "config" || key == "authorize-image-preparation" {
			continue
		}
		spec, ok := settingSpecs()[key]
		if !ok || value == "" {
			continue
		}
		if spec.kind == "bool" || spec.kind == "int" || spec.kind == "int64" {
			output[key] = json.RawMessage(value)
			continue
		}
		output[key], _ = json.Marshal(value)
	}
	return output
}

func merge(values settings, tiers ...settings) settings {
	result := settings{}
	for key, value := range values {
		result[key] = value
	}
	for _, tier := range tiers {
		for key, value := range tier {
			result[key] = value
		}
	}
	return result
}

func (values settings) validate(action string) error {
	if values["backend"] != "gce" || values["mode"] != "outbound" || values["reverse-transport"] != "tls" {
		return errors.New("GCE supports only --backend gce, outbound mode, and TLS reverse transport")
	}
	for _, key := range []string{"linux-capacity", "total-capacity", "log-max-bytes", "rpc-concurrency", "max-message-bytes", "reconnect-attempts", "limit", "offset"} {
		if values.int64(key) < 0 && key != "reconnect-attempts" {
			return fmt.Errorf("negative %s", key)
		}
	}
	if limit := values.integer("max-message-bytes"); limit != 0 && (limit < 1<<10 || limit > 128<<20) {
		return errors.New("invalid reverse message limit")
	}
	if values.integer("rpc-concurrency") > 65536 {
		return errors.New("reverse concurrency is too large")
	}
	for _, key := range []string{"startup-timeout", "shutdown-timeout", "poll-interval", "reconnect-initial-delay", "reconnect-max-delay"} {
		if values.duration(key) <= 0 {
			return fmt.Errorf("%s must be positive", key)
		}
	}
	if values.duration("reconnect-max-delay") < values.duration("reconnect-initial-delay") || values.duration("reconnect-reset-after") < 0 {
		return errors.New("invalid reconnect delays")
	}
	if values.duration("log-max-age") < 72*time.Hour {
		return errors.New("log-max-age must be at least 72h")
	}
	if action == "setup" || action == "upgrade" {
		if values.duration("timeout") <= 0 || values.duration("bootstrap-timeout") <= 0 || values.duration("bootstrap-timeout") > 45*time.Minute {
			return errors.New("invalid preparation timeout")
		}
		switch values["progress"] {
		case "auto", "linear", "interactive":
		default:
			return errors.New("invalid preparation progress mode")
		}
	}
	cert, key := values["tls-cert"], values["tls-key"]
	if (cert == "") != (key == "") {
		return errors.New("TLS client cert and key must be supplied together")
	}
	file, env := values["shared-key-file"], values["shared-key-env"]
	switch values["reverse-auth"] {
	case "mtls":
		if file != "" || env != "" || action == "server" && cert == "" {
			return errors.New("mTLS requires a client certificate and does not take a shared key")
		}
	case "mutual-key":
		if (file == "") == (env == "") || cert != "" || env != "" && !envName.MatchString(env) {
			return errors.New("mutual-key requires exactly one shared-key reference and no client certificate")
		}
	default:
		return errors.New("unsupported reverse authentication mode")
	}
	if action == "server" && (values["owner"] == "" || values["collector"] == "") {
		return errors.New("server requires owner and collector")
	}
	if action == "logs" {
		switch values["stream"] {
		case "", "all", "stdout", "stderr":
		default:
			return errors.New("invalid log stream")
		}
		if values.boolean("json") && values["stream"] != "" {
			return errors.New("--json cannot be combined with --stream")
		}
	}
	return nil
}
