//go:build linux

package pulsegce

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

const WorkerUID = 491
const WorkerGID = 491
const WorkerHome = "/var/lib/pulse-worker"
const guestBin = "/opt/pulse-gce/bin"

const metadataRoot = "http://169.254.169.254/computeMetadata/v1/"
const CaptureBudget = 256

type guest struct {
	metadata, endpoint  *http.Client
	base, id, challenge string
	serialKey           string
}

func RunGuest(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	control := &guest{metadata: privateHTTP(), endpoint: privateHTTP()}
	var err error
	control.id, err = control.attribute(ctx, "pulse-launch")
	if err != nil {
		return err
	}
	control.challenge, err = control.attribute(ctx, "pulse-challenge")
	if err != nil {
		return err
	}
	control.base, err = control.attribute(ctx, "pulse-endpoint")
	if err != nil {
		return err
	}
	parsed, err := url.Parse(control.base)
	if !launchIDPattern.MatchString(control.id) || !digestPattern.MatchString(control.challenge+control.challenge) || err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return errors.New("invalid guest launch metadata")
	}
	if err := isolateGuest(ctx, parsed.Hostname()); err != nil {
		return err
	}
	lease, err := control.acquire(ctx)
	if err != nil {
		return err
	}
	return control.execute(ctx, lease)
}

func privateHTTP() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport, Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (control *guest) attribute(ctx context.Context, name string) (string, error) {
	return control.metadataText(ctx, "instance/attributes/"+name, 4096)
}
func (control *guest) metadataText(ctx context.Context, path string, limit int64) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataRoot+path, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Metadata-Flavor", "Google")
	response, err := control.metadata.Do(request)
	if err != nil {
		return "", errors.New("guest metadata unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Metadata-Flavor") != "Google" {
		return "", errors.New("guest metadata rejected")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return "", errors.New("invalid guest metadata")
	}
	return string(data), nil
}

func (control *guest) call(ctx context.Context, purpose string, data []byte) (*http.Response, error) {
	audience := guestAudience(control.base, control.id, control.challenge, purpose)
	query := url.Values{"audience": {audience}, "format": {"full"}}
	token, err := control.metadataText(ctx, "instance/service-accounts/default/identity?"+query.Encode(), 16384)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, audience, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.GetBody = nil
	return control.endpoint.Do(request)
}

func (control *guest) acquire(ctx context.Context) (leaseEnvelope, error) {
	for {
		response, err := control.call(ctx, "lease", nil)
		if err != nil {
			return leaseEnvelope{}, errors.New("lease response lost or unavailable; will not redeem again")
		}
		switch response.StatusCode {
		case http.StatusOK:
			var lease leaseEnvelope
			key := response.Header.Get("Pulse-Launch-Key")
			err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&lease)
			_ = response.Body.Close()
			if err != nil || len(lease.Lease) == 0 || len(lease.Lease) > 1<<20 {
				return leaseEnvelope{}, errors.New("invalid supplied lease response")
			}
			if key != "" {
				if !launchKeyPattern.MatchString(key) || key != control.id {
					return leaseEnvelope{}, errors.New("invalid cloud launch key")
				}
				control.serialKey = key
				receipt, stop := context.WithTimeout(ctx, 3*time.Second)
				ack, _ := control.call(receipt, "receipt", nil)
				if ack != nil {
					_ = ack.Body.Close()
				}
				stop()
			}
			return lease, nil
		case http.StatusConflict:
			_ = response.Body.Close()
			if wait(ctx, time.Second) {
				continue
			}
			return leaseEnvelope{}, ctx.Err()
		default:
			_ = response.Body.Close()
			return leaseEnvelope{}, errors.New("lease handoff declined")
		}
	}
}

func isolateGuest(ctx context.Context, host string) error {
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return errors.New("cannot resolve guest control endpoint for network isolation")
	}
	return isolateAddresses(ctx, addresses)
}

func isolateAddresses(ctx context.Context, addresses []net.IPAddr) error {
	ipv4 := []string{"169.254.169.254", "169.254.0.0/16"}
	ipv6 := []string{"fd20:ce::254", "fe80::/10"}
	for _, address := range addresses {
		if address.IP.To4() != nil {
			ipv4 = append(ipv4, address.IP.String())
		} else {
			ipv6 = append(ipv6, address.IP.String())
		}
	}
	for _, family := range []struct {
		tool    string
		targets []string
	}{{"iptables", ipv4}, {"ip6tables", ipv6}} {
		for _, target := range family.targets {
			args := []string{"-w", "5", "-I", "OUTPUT", "-m", "owner", "!", "--uid-owner", "0", "-d", target, "-j", "REJECT"}
			if err := exec.CommandContext(ctx, "/opt/pulse-gce/tools/bin/"+family.tool, args...).Run(); err != nil {
				return errors.New("cannot enforce worker network isolation")
			}
		}
	}
	return nil
}

type spool struct {
	mu    sync.Mutex
	queue chan GuestRecord
	lost  int64
}

func (spool *spool) write(kind string, data []byte) {
	spool.mu.Lock()
	defer spool.mu.Unlock()
	if spool.lost > 0 {
		select {
		case spool.queue <- GuestRecord{Kind: "gap", DroppedBytes: spool.lost, Timestamp: time.Now()}:
			spool.lost = 0
		default:
			spool.lost += int64(len(data))
			return
		}
	}
	select {
	case spool.queue <- GuestRecord{Kind: kind, Data: append([]byte(nil), data...), Timestamp: time.Now()}:
	default:
		spool.lost += int64(len(data))
	}
}

type captureWriter struct {
	spool *spool
	kind  string
}

func (writer captureWriter) Write(data []byte) (int, error) {
	length := len(data)
	for len(data) > 0 {
		count := min(api.MaxLogRecordBytes, len(data))
		writer.spool.write(writer.kind, data[:count])
		data = data[count:]
	}
	return length, nil
}

func (control *guest) execute(ctx context.Context, lease leaseEnvelope) error {
	return control.executeLease(ctx, lease, leaseCommand, 3*time.Second)
}

func leaseCommand(ctx context.Context, args []string) *exec.Cmd {
	child := exec.CommandContext(ctx, guestBin+"/c2j", args...)
	child.Dir = WorkerHome
	child.Env = []string{"HOME=" + WorkerHome, "USER=pulse-worker", "LOGNAME=pulse-worker", "LANG=C.UTF-8", "PATH=" + guestBin + ":/opt/pulse-gce/tools/bin:/nix/var/nix/profiles/default/bin:/usr/bin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "NIX_REMOTE=daemon"}
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL, Credential: &syscall.Credential{Uid: WorkerUID, Gid: WorkerGID}}
	return child
}

func (control *guest) executeLease(ctx context.Context, lease leaseEnvelope, command func(context.Context, []string) *exec.Cmd, drainLimit time.Duration) error {
	output := &spool{queue: make(chan GuestRecord, CaptureBudget)}
	capture, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	sent := make(chan error, 1)
	go func() { sent <- control.send(capture, output.queue) }()
	seconds := 8 * time.Minute
	if raw, err := control.attribute(ctx, "pulse-watchdog-seconds"); err == nil {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 86400 {
			return errors.New("invalid watchdog duration")
		}
		seconds = time.Duration(parsed) * time.Second
	}
	workerCtx, cancel := context.WithTimeout(ctx, seconds)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return errors.New("cannot create protected lease pipe")
	}
	defer reader.Close()
	defer writer.Close()
	args := []string{"run", "with-lease", "--ci", "--health-port", "0", "--lease-file", "-", "--jobdb", lease.Job.JobDB, "--job-id", lease.Job.JobID, "--execution-base", lease.Allocation.Base, "--execution-cpu", fmt.Sprintf("%dm", lease.Allocation.CPUMillis), "--execution-memory", c2jBytes(lease.Allocation.MemoryBytes), "--execution-ephemeral-storage", c2jBytes(lease.Allocation.ScratchBytes)}
	for _, capability := range lease.Allocation.Capabilities {
		args = append(args, "--execution-capability", capability)
	}
	child := command(workerCtx, args)
	child.Cancel = func() error { return syscall.Kill(-child.Process.Pid, syscall.SIGKILL) }
	child.Stdin = reader
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return errors.New("cannot create stdout capture pipe")
	}
	defer stdout.Close()
	defer stdoutWriter.Close()
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		return errors.New("cannot create stderr capture pipe")
	}
	defer stderr.Close()
	defer stderrWriter.Close()
	child.Stdout, child.Stderr = stdoutWriter, stderrWriter
	if err := child.Start(); err != nil {
		output.queue <- GuestRecord{Kind: "failed", Timestamp: time.Now()}
		close(output.queue)
		return finishCapture(sent)
	}
	output.queue <- GuestRecord{Kind: "start", Timestamp: time.Now()}
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	drained := make(chan error, 2)
	copyOutput := func(pipe *os.File, kind string) {
		_, err := io.Copy(captureWriter{output, kind}, pipe)
		drained <- err
	}
	go copyOutput(stdout, "stdout")
	go copyOutput(stderr, "stderr")
	_ = reader.Close()
	delivered := make(chan error, 1)
	go func() { _, err := io.WriteString(writer, string(lease.Lease)); _ = writer.Close(); delivered <- err }()
	_ = child.Wait()
	_ = writer.Close()
	<-delivered
	incomplete := false
	drain := time.NewTimer(drainLimit)
	for remaining := 2; remaining > 0; {
		select {
		case err := <-drained:
			remaining--
			incomplete = incomplete || err != nil
		case <-drain.C:
			incomplete = true
			_ = stdout.Close()
			_ = stderr.Close()
			for range remaining {
				<-drained
			}
			remaining = 0
		}
	}
	drain.Stop()
	_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
	flush := time.NewTimer(12 * time.Second)
	defer flush.Stop()
	enqueue := func(record GuestRecord) bool {
		select {
		case output.queue <- record:
			return true
		case <-flush.C:
			return false
		case <-capture.Done():
			return false
		}
	}
	if output.lost > 0 && !enqueue(GuestRecord{Kind: "gap", DroppedBytes: output.lost, Timestamp: time.Now()}) {
		return errors.New("could not flush guest capture gap")
	}
	if incomplete && !enqueue(GuestRecord{Kind: "gap", Timestamp: time.Now()}) {
		return errors.New("could not flush undrained pipe marker")
	}
	if child.ProcessState != nil {
		code := child.ProcessState.ExitCode()
		terminal := GuestRecord{Kind: "exit", Timestamp: time.Now()}
		if code >= 0 {
			terminal.ExitCode = &code
		} else if status, ok := child.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			terminal.Signal = int(status.Signal())
		} else {
			return errors.New("native process termination status unavailable")
		}
		if !enqueue(terminal) {
			return errors.New("could not flush observed process exit")
		}
	}
	close(output.queue)
	return finishCapture(sent)
}

func finishCapture(sent <-chan error) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case err := <-sent:
		return err
	case <-timer.C:
		return errors.New("guest capture acknowledgement deadline exceeded")
	}
}

func (control *guest) send(ctx context.Context, queue <-chan GuestRecord) error {
	if control.serialKey != "" {
		return control.sendSerial(ctx, queue)
	}
	sequence := uint64(0)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case record, open := <-queue:
			if !open {
				return nil
			}
			sequence++
			record.Sequence = sequence
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			for {
				response, err := control.call(ctx, "ingest", data)
				if err == nil {
					code := response.StatusCode
					_ = response.Body.Close()
					if code == http.StatusNoContent {
						break
					}
					if code >= 400 && code < 500 {
						return errors.New("guest transcript ingest declined")
					}
				}
				if !wait(ctx, time.Second) {
					return ctx.Err()
				}
			}
		}
	}
}

func (control *guest) sendSerial(ctx context.Context, queue <-chan GuestRecord) error {
	serial, err := openGuestSerial()
	if err != nil {
		return errors.New("cannot open guest serial diagnostics")
	}
	defer serial.Close()
	if _, err := fmt.Fprintf(serial, "PULSE_GCE_V1 %s handoff\n", control.serialKey); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case record, ok := <-queue:
			if !ok {
				return nil
			}
			if !oneOf(record.Kind, "start", "failed", "exit", "gap") {
				continue
			}
			if _, err := fmt.Fprintf(serial, "PULSE_GCE_V1 %s %s\n", control.serialKey, record.Kind); err != nil {
				return err
			}
		}
	}
}

func guestSmoke(ctx context.Context, target *url.URL, addresses []net.IPAddr) (map[string]string, error) {
	if err := isolateAddresses(ctx, addresses); err != nil {
		return nil, err
	}
	tools := map[string]string{}
	for name, args := range map[string][]string{"bash": {"--version"}, "uname": {"--version"}, "git": {"--version"}, "curl": {"--version"}, "jq": {"--version"}, "tar": {"--version"}, "gzip": {"--version"}, "xz": {"--version"}, "unzip": {"-v"}, "ssh": {"-V"}, "nix": {"--version"}, "go": {"version"}, "node": {"--version"}, "pnpm": {"--version"}, "python3": {"--version"}, "uv": {"--version"}} {
		data, err := workerCommand(ctx, name, args...).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("guest cannot run locked tool %s", name)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
		if first == "" || len(first) > 300 {
			return nil, errors.New("invalid tool version output")
		}
		tools[name] = first
	}
	approved := workerCommand(ctx, "curl", "-sS", "--max-time", "2", "-H", "Metadata-Flavor: Google", metadataRoot+"instance/id")
	if err := approved.Run(); err == nil {
		return nil, errors.New("unprivileged worker can read metadata")
	}
	port := target.Port()
	if port == "" {
		port = "443"
	}
	for _, address := range addresses {
		ip := address.IP.String()
		if address.IP.To4() == nil {
			ip = "[" + ip + "]"
		}
		resolve := target.Hostname() + ":" + port + ":" + ip
		blocked := workerCommand(ctx, "curl", "-sS", "--max-time", "2", "--resolve", resolve, target.String()+"/")
		if err := blocked.Run(); err == nil {
			return nil, errors.New("unprivileged worker can reach guest control")
		}
	}
	return tools, nil
}

func workerCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	if name != "nix" {
		name = "/opt/pulse-gce/tools/bin/" + name
	} else {
		name = "/nix/var/nix/profiles/default/bin/nix"
	}
	child := exec.CommandContext(ctx, name, args...)
	child.Dir = WorkerHome
	child.Env = []string{"HOME=" + WorkerHome, "NIX_REMOTE=daemon", "PATH=/opt/pulse-gce/tools/bin:/nix/var/nix/profiles/default/bin:/usr/bin:/bin"}
	child.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: WorkerUID, Gid: WorkerGID}}
	return child
}

func RunCanary(ctx context.Context) error {
	control := &guest{metadata: privateHTTP(), endpoint: privateHTTP()}
	endpoint, err := control.attribute(ctx, "pulse-endpoint")
	if err != nil {
		return err
	}
	challenge, err := control.attribute(ctx, "pulse-challenge")
	if err != nil {
		return err
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || !digestPattern.MatchString(challenge+challenge) {
		return errors.New("invalid canary identity inputs")
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, parsed.Hostname())
	if err != nil || len(addresses) == 0 {
		return errors.New("cannot resolve canary endpoint")
	}
	if err := control.restrictCanaryNetwork(ctx, parsed.Hostname(), addresses); err != nil {
		return err
	}
	tools, err := guestSmoke(ctx, parsed, addresses)
	if err != nil {
		return err
	}
	audience := endpoint + "/prepare-canary/" + challenge
	if err := control.authenticateCanary(ctx, audience); err != nil {
		return err
	}
	file, err := os.Open(guestBin + "/c2j")
	if err != nil {
		return err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return err
	}
	native := workerCommand(ctx, "nix", "store", "ping", "--store", "daemon")
	if err := native.Run(); err != nil {
		return errors.New("Nix daemon unavailable to unprivileged worker")
	}
	cmd := exec.CommandContext(ctx, guestBin+"/c2j", "run", "with-lease", "--help")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: WorkerUID, Gid: WorkerGID}}
	if err := cmd.Run(); err != nil {
		return errors.New("canary c2j supplied lease command unavailable")
	}
	tools["c2j"] = "supplied-lease command verified"
	release, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return err
	}
	var ubuntu, releaseVersion bool
	for _, line := range strings.Split(string(release), "\n") {
		if oneOf(line, "ID=ubuntu", "ID=\"ubuntu\"") {
			ubuntu = true
		}
		if oneOf(line, "VERSION_ID=26.04", "VERSION_ID=\"26.04\"") {
			releaseVersion = true
		}
	}
	if !ubuntu || !releaseVersion {
		return errors.New("canary is not Ubuntu 26.04")
	}
	memoryInfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return err
	}
	fields := strings.Fields(string(memoryInfo))
	if len(fields) < 3 || fields[0] != "MemTotal:" || fields[2] != "kB" {
		return errors.New("cannot measure physical memory")
	}
	memory, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return err
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(WorkerHome, &disk); err != nil {
		return err
	}
	evidence := canaryEvidence{Arch: runtime.GOARCH, Digest: hex.EncodeToString(hasher.Sum(nil)), Release: "26.04", Contract: imageContract, CPUMillis: int64(runtime.NumCPU())*1000 - 200, MemoryBytes: memory*1024 - (512 << 20), ScratchBytes: int64(disk.Bavail)*disk.Bsize - (1 << 30), Tools: tools}
	serial, err := openGuestSerial()
	if err != nil {
		return err
	}
	defer serial.Close()
	payload, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(serial, "%s %s %s\n", readinessPrefix, challenge, payload)
	return err
}

func openGuestSerial() (*os.File, error) {
	device := "/dev/ttyS0"
	if info, err := os.Stat("/dev/ttyAMA0"); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		device = "/dev/ttyAMA0"
	}
	return os.OpenFile(device, os.O_WRONLY, 0)
}

func (control *guest) authenticateCanary(ctx context.Context, audience string) error {
	for {
		token, err := control.metadataText(ctx, "instance/service-accounts/default/identity?"+url.Values{"audience": {audience}, "format": {"full"}}.Encode(), 16384)
		if err != nil || token == "" {
			return errors.New("canary could not obtain full Google identity")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, audience, nil)
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := control.endpoint.Do(request)
		if err != nil {
			return errors.New("canary could not reach its private TLS endpoint")
		}
		_ = response.Body.Close()
		if response.StatusCode == http.StatusNoContent {
			return nil
		}
		if response.StatusCode != http.StatusConflict {
			return errors.New("canary identity not verified")
		}
		if !wait(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

func (control *guest) restrictCanaryNetwork(ctx context.Context, hostname string, addresses []net.IPAddr) error {
	transport := control.endpoint.Transport.(*http.Transport)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != hostname {
			return nil, errors.New("canary endpoint outside allowlist")
		}
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		var last error
		for _, candidate := range addresses {
			connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
			if err == nil {
				return connection, nil
			}
			last = err
		}
		return nil, last
	}
	for _, family := range []struct {
		tool, metadata string
		ipv4           bool
	}{{"iptables", "169.254.169.254", true}, {"ip6tables", "fd20:ce::254", false}} {
		run := func(args ...string) error {
			command := exec.CommandContext(ctx, "/opt/pulse-gce/tools/bin/"+family.tool, append([]string{"-w", "5"}, args...)...)
			if err := command.Run(); err != nil {
				return errors.New("cannot enforce canary-only egress")
			}
			return nil
		}
		chain := "PULSE_CANARY"
		if err := run("-N", chain); err != nil {
			return err
		}
		if err := run("-A", chain, "-o", "lo", "-j", "RETURN"); err != nil {
			return err
		}
		if err := run("-A", chain, "-m", "owner", "--uid-owner", "0", "-d", family.metadata, "-j", "RETURN"); err != nil {
			return err
		}
		for _, address := range addresses {
			if (address.IP.To4() != nil) != family.ipv4 {
				continue
			}
			if err := run("-A", chain, "-m", "owner", "--uid-owner", "0", "-d", address.IP.String(), "-j", "RETURN"); err != nil {
				return err
			}
		}
		if err := run("-A", chain, "-j", "REJECT"); err != nil {
			return err
		}
		if err := run("-I", "OUTPUT", "1", "-j", chain); err != nil {
			return err
		}
	}
	return nil
}

func c2jBytes(bytes int64) string {
	return fmt.Sprintf("%d.%03dk", bytes/1000, bytes%1000)
}
