//go:build linux

package pulsegce_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	gce "github.com/colony-2/pulse-gce"
	"github.com/colony-2/pulse-gce/cli"
	"golang.org/x/sys/unix"
)

const prepCommit = "1234567890abcdef1234567890abcdef12345678"
const prepAccount = "pulse-prep@worker-test.iam.gserviceaccount.com"
const canaryAccount = "pulse-check@worker-test.iam.gserviceaccount.com"
const bakeAccount = "pulse-bake@worker-test.iam.gserviceaccount.com"
const prepProject = "/compute/v1/projects/image-test/global/images"
const prepZone = "/compute/v1/projects/worker-test/zones/us-central1-a"
const impersonatePath = "/v1/projects/-/serviceAccounts/" + prepAccount + ":generateAccessToken"

type preparationCloud struct {
	test                                                                       *testing.T
	images                                                                     map[string]gce.FixtureImage
	vm, disks                                                                  map[string]*prepVM
	objects                                                                    map[string]gce.FixtureBuildObject
	key                                                                        *rsa.PrivateKey
	next, inserts, uploads, downloads, publications, exchanges, impersonations int
	proofFailure, authFailure                                                  string
	adc                                                                        string
}

type prepVM struct {
	id, disk, source, name, challenge, account, phase, public, script, proof, nonce, manifest, arch string
	key                                                                                             *ecdh.PrivateKey
	objects                                                                                         []gce.FixtureBuildObject
	metadata                                                                                        []map[string]string
	stopped, delivered, autoDelete                                                                  bool
}

func TestOffCloudImageCommands(test *testing.T) {
	for _, adc := range []string{"workstation", "federated"} {
		test.Run(adc, func(test *testing.T) {
			binary, err := os.Executable()
			if err != nil {
				test.Fatal(err)
			}
			dir := test.TempDir()
			installed := filepath.Join(dir, "bin", "pulse-gce")
			fixtureWrite(test, installed, fixtureRead(test, binary), 0700)
			child := exec.Command(installed, "-test.run=^TestPrepareCommandSubprocess$", "-test.v")
			child.Env = append(os.Environ(), "PULSE_PREP_FIXTURE="+adc, "PULSE_PREP_HOME="+dir)
			data, err := child.CombinedOutput()
			if err != nil {
				test.Fatalf("off-cloud invocation: %v\n%s", err, data)
			}
			test.Logf("%s", data)
		})
	}
}

func fixtureWrite(test *testing.T, path string, data []byte, mode os.FileMode) {
	test.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		test.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		test.Fatal(err)
	}
}

func fixtureRead(test *testing.T, path string) []byte {
	test.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		test.Fatal(err)
	}
	return data
}

func prohibitSockets() error {
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 2, K: unix.SYS_BIND},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: unix.SYS_CONNECT},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	if errno != 0 {
		return errno
	}
	return nil
}

func TestPrepareCommandSubprocess(test *testing.T) {
	adc := os.Getenv("PULSE_PREP_FIXTURE")
	if adc == "" {
		test.Skip("spawned by TestOffCloudImageCommands")
	}
	if err := prohibitSockets(); err != nil {
		test.Fatal(err)
	}
	home := os.Getenv("PULSE_PREP_HOME")
	test.Setenv("HOME", home)
	test.Setenv("PATH", filepath.Join(home, "minimal-bin"))
	for arch, machine := range map[string]uint16{"arm64": 183, "amd64": 62} {
		header := make([]byte, 64)
		copy(header, "\x7fELF\x02\x01\x01")
		binary.LittleEndian.PutUint16(header[16:], 2)
		binary.LittleEndian.PutUint16(header[18:], machine)
		binary.LittleEndian.PutUint32(header[20:], 1)
		binary.LittleEndian.PutUint16(header[52:], 64)
		fixtureWrite(test, filepath.Join(home, "libexec", "pulse-gce", "pulse-gce-guest-"+arch), header, 0700)
	}
	tools := filepath.Join(home, "libexec", "pulse-gce", "tools")
	fixtureWrite(test, filepath.Join(tools, "git"), []byte(`#!/bin/sh
set -eu
case "$1" in
ls-remote) test "$4" = refs/heads/main; printf '%s\trefs/heads/main\n' '`+prepCommit+`' ;;
fetch) test "$5" = '`+prepCommit+`' ;;
rev-parse) printf '%s\n' '`+prepCommit+`' ;;
init|checkout) ;;
*) exit 2 ;;
esac
`), 0700)
	fixtureWrite(test, filepath.Join(tools, "go"), []byte(`#!/bin/sh
set -eu
case "$1" in
env) echo go1.26.fixture ;;
build) /bin/cp "$HOME/libexec/pulse-gce/pulse-gce-guest-$GOARCH" "$6" ;;
version) printf 'fixture: go1.26.fixture\n\tvcs.revision=`+prepCommit+`\n\tvcs.modified=false\n' ;;
*) exit 2 ;;
esac
`), 0700)
	config := filepath.Join(home, ".pulse", "gce", "preparation.json")
	fixtureWrite(test, config, []byte(`{"owner":"fixture","project":"worker-test","project-number":"1001","image-project":"image-test","image-project-number":"2002","zone":"us-central1-a","subnet":"projects/worker-test/regions/us-central1/subnetworks/private","guest-account":"pulse-guest@worker-test.iam.gserviceaccount.com","build-account":"`+bakeAccount+`","canary-account":"`+canaryAccount+`","preparation-account":"`+prepAccount+`","build-bucket":"input-fixture"}`), 0600)
	credentials := filepath.Join(home, "adc.json")
	impersonation := "https://iamcredentials.googleapis.com" + impersonatePath
	if adc == "workstation" {
		credentials = filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
		test.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		fixtureWrite(test, credentials, []byte(`{"type":"impersonated_service_account","service_account_impersonation_url":"`+impersonation+`","source_credentials":{"type":"authorized_user","client_id":"fixture-client","client_secret":"fixture","refresh_token":"fixture-refresh"}}`), 0600)
	} else {
		test.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentials)
		subject := filepath.Join(home, "subject.txt")
		fixtureWrite(test, subject, []byte("federated-subject"), 0600)
		fixtureWrite(test, credentials, []byte(`{"type":"external_account","audience":"//iam.googleapis.com/projects/7777/locations/global/workloadIdentityPools/approved/providers/fixture","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://sts.googleapis.com/v1/token","service_account_impersonation_url":"`+impersonation+`","credential_source":{"file":"`+subject+`"}}`), 0600)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		test.Fatal(err)
	}
	cloud := &preparationCloud{test: test, adc: adc, key: key, images: map[string]gce.FixtureImage{}, vm: map[string]*prepVM{}, disks: map[string]*prepVM{}, objects: map[string]gce.FixtureBuildObject{}, next: 3000}
	http.DefaultTransport = roundTripFunc(cloud.roundTrip)
	run := func(action string) error {
		root := cli.NewCommand()
		root.SetArgs([]string{action, "--c2j-version", "main"})
		root.SetOut(io.Discard)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel()
		return root.ExecuteContext(ctx)
	}
	check := func(inserts, publications int) {
		if cloud.inserts != inserts || cloud.publications != publications || cloud.uploads != inserts*2 || cloud.downloads != inserts*2 || cloud.exchanges != inserts || len(cloud.objects)+len(cloud.vm)+len(cloud.disks) != 0 {
			test.Fatalf("unexpected staging/verification counts: inserts=%d publications=%d uploads=%d downloads=%d exchanges=%d leftover objects=%d vms=%d disks=%d", cloud.inserts, cloud.publications, cloud.uploads, cloud.downloads, cloud.exchanges, len(cloud.objects), len(cloud.vm), len(cloud.disks))
		}
	}
	if err := run("setup"); err != nil {
		test.Fatal(err)
	}
	check(2, 2)
	if err := run("setup"); err != nil {
		test.Fatal(err)
	}
	check(2, 2)
	if err := run("upgrade"); err != nil {
		test.Fatal(err)
	}
	check(4, 4)
	if cloud.impersonations < 3 {
		test.Fatal("commands did not refresh preparation ADC")
	}
	if adc == "workstation" {
		var newest gce.FixtureImage
		for _, image := range cloud.images {
			if image.Architecture == "X86_64" && image.CreationTimestamp > newest.CreationTimestamp {
				newest = image
			}
		}
		newest.Labels["pulse-build-a"] = strings.Repeat("a", 32)
		if err := run("setup"); err != nil {
			test.Fatal(err)
		}
		check(5, 5)
		checkProofs(test, cloud)
		initial := fixtureRead(test, config)
		cloud.proofFailure = "wrong-account"
		if err := run("upgrade"); err == nil || !strings.Contains(err.Error(), "exact instance identity") {
			test.Fatalf("invalid proof: %v", err)
		}
		check(7, 5)
		cloud.proofFailure = ""
		if err := run("setup"); err != nil {
			test.Fatal(err)
		}
		check(7, 5)
		cloud.authFailure = "denied"
		if err := run("upgrade"); err == nil {
			test.Fatal("denied credentials were accepted")
		}
		check(7, 5)
		fixtureWrite(test, credentials, []byte(`{"type":"invalid"}`), 0600)
		if err := run("setup"); err == nil || !strings.Contains(err.Error(), "credentials unavailable") {
			test.Fatalf("invalid ADC fallback: %v", err)
		}
		if !bytes.Equal(initial, fixtureRead(test, config)) {
			test.Fatal("failed command saved settings")
		}
	}
}

func checkProofs(test *testing.T, cloud *preparationCloud) {
	test.Helper()
	key, err := gce.FixturePrepareKey()
	if err != nil {
		test.Fatal(err)
	}
	other, err := gce.FixturePrepareKey()
	if err != nil {
		test.Fatal(err)
	}
	challenge := strings.Repeat("a", 32)
	vm := &prepVM{id: "1234", account: canaryAccount}
	for _, failure := range []string{"", "wrong-account", "wrong-instance", "wrong-audience", "unsigned", "expired", "wrong-digest", "wrong-key", "replay", "oversized", "malformed"} {
		cloud.proofFailure = failure
		digest := "c2j-digest"
		if failure == "wrong-digest" {
			digest = "wrong"
		}
		proof, err := gce.FixtureCanaryRecord(key.PublicKey().Bytes(), challenge, digest, "guest-digest", "amd64", func(aud string) string { return cloud.sign(vm, aud) })
		if err != nil {
			test.Fatal(err)
		}
		_, record, _ := strings.Cut(strings.TrimSpace(proof), challenge+" ")
		useKey, useChallenge := key, challenge
		switch failure {
		case "wrong-key":
			useKey = other
		case "replay":
			useChallenge = strings.Repeat("b", 32)
		case "oversized":
			record += strings.Repeat("A", 50<<10)
		case "malformed":
			record = "broken"
		}
		err = gce.FixtureVerifyProof(useKey, useChallenge, vm.id, vm.account, record)
		if (failure != "") != (err != nil) {
			test.Fatalf("proof case %q: %v", failure, err)
		}
	}
	cloud.proofFailure = ""
}

func prepResponse(status int, data any, request *http.Request) *http.Response {
	encoded, _ := json.Marshal(data)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(encoded)), Request: request}
}

func (cloud *preparationCloud) seq() string { cloud.next++; return strconv.Itoa(cloud.next) }

func (cloud *preparationCloud) roundTrip(request *http.Request) (*http.Response, error) {
	data := []byte(nil)
	if request.Body != nil {
		data, _ = io.ReadAll(request.Body)
		_ = request.Body.Close()
	}
	reply := func(status int, data any) (*http.Response, error) { return prepResponse(status, data, request), nil }
	host, path, query := request.URL.Host, request.URL.Path, request.URL.Query()
	auth := request.Header.Get("Authorization")
	switch host {
	case "oauth2.googleapis.com", "accounts.google.com":
		if cloud.adc != "workstation" || !strings.Contains(string(data), "fixture-refresh") {
			cloud.test.Fatalf("unexpected OAuth flow: %s", path)
		}
		return reply(200, map[string]any{"access_token": "source", "token_type": "Bearer", "expires_in": 3600})
	case "iamcredentials.googleapis.com":
		if path != impersonatePath || auth != "Bearer source" || !bytes.Contains(data, []byte("auth/cloud-platform")) {
			cloud.test.Fatalf("wrong impersonation request: %s", path)
		}
		if cloud.authFailure != "" {
			return reply(403, nil)
		}
		cloud.impersonations++
		return reply(200, map[string]string{"accessToken": "preparation-adc", "expireTime": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)})
	case "sts.googleapis.com":
		form, _ := url.ParseQuery(string(data))
		if form.Get("subject_token") == "federated-subject" && cloud.adc == "federated" {
			return reply(200, map[string]any{"access_token": "source", "token_type": "Bearer", "expires_in": 3600})
		}
		conditions := form.Get("options")
		for object := range cloud.objects {
			if !strings.Contains(conditions, "resource.name == 'projects/_/buckets/input-fixture/objects/"+object+"'") {
				cloud.test.Fatalf("unscoped exchange %s", conditions)
			}
		}
		if path != "/v1/token" || auth != "" || form.Get("subject_token") != "preparation-adc" || len(cloud.objects) != 2 || strings.Count(conditions, "resource.name ==") != 2 || !strings.Contains(conditions, "inRole:roles/storage.objectViewer") {
			cloud.test.Fatal("incorrect CAB token exchange")
		}
		cloud.exchanges++
		return reply(200, map[string]any{"access_token": "download-only", "token_type": "Bearer", "expires_in": 300})
	case "www.googleapis.com":
		if path != "/oauth2/v3/certs" || auth != "" {
			cloud.test.Fatal("unexpected cert request")
		}
		return reply(200, map[string]any{"keys": []map[string]string{{"kid": "fixture", "alg": "RS256", "kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(cloud.key.N.Bytes()), "e": "AQAB"}}})
	case "compute.googleapis.com", "storage.googleapis.com":
		if auth != "Bearer preparation-adc" {
			cloud.test.Fatalf("wrong effective ADC for %s", host)
		}
	default:
		cloud.test.Fatalf("unexpected caller network use: %s", request.URL)
	}
	if host == "storage.googleapis.com" {
		if request.Method == http.MethodPost && path == "/upload/storage/v1/b/input-fixture/o" {
			name := query.Get("name")
			if query.Get("ifGenerationMatch") != "0" || query.Get("uploadType") != "media" || !strings.HasPrefix(name, "pulse-build/") || !strings.HasPrefix(string(data), "\x7fELF") {
				cloud.test.Fatal("non-executable or unguarded Storage upload")
			}
			object := gce.FixtureBuildObject{Name: name, Generation: cloud.seq(), Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
			cloud.objects[name] = object
			cloud.uploads++
			return reply(200, map[string]string{"bucket": "input-fixture", "name": name, "generation": object.Generation})
		}
		if request.Method == http.MethodDelete && strings.HasPrefix(path, "/storage/v1/b/input-fixture/o/") {
			name := strings.TrimPrefix(path, "/storage/v1/b/input-fixture/o/")
			object := cloud.objects[name]
			if object.Generation == "" || query.Get("generation") != object.Generation || query.Get("ifGenerationMatch") != object.Generation {
				cloud.test.Fatal("unguarded object deletion")
			}
			delete(cloud.objects, name)
			return reply(204, nil)
		}
		cloud.test.Fatalf("unexpected Storage operation: %s %s", request.Method, path)
	}
	return cloud.compute(request, data)
}

func (cloud *preparationCloud) compute(request *http.Request, data []byte) (*http.Response, error) {
	path := request.URL.Path
	reply := func(status int, data any) (*http.Response, error) { return prepResponse(status, data, request), nil }
	operation := func(name, target, id, zone string) map[string]string {
		return map[string]string{"name": name, "targetLink": "https://compute.googleapis.com" + target, "targetId": id, "status": "DONE", "zone": zone}
	}
	if strings.Contains(path, "/ubuntu-os-cloud/global/images/family/") && request.Method == http.MethodGet {
		arch := strings.TrimPrefix(path, "/compute/v1/projects/ubuntu-os-cloud/global/images/family/ubuntu-2604-lts-")
		detail := map[string][2]string{"arm64": {"81", "ARM64"}, "amd64": {"82", "X86_64"}}[arch]
		if detail[0] == "" {
			cloud.test.Fatalf("unexpected Ubuntu family: %s", path)
		}
		return reply(200, gce.FixtureImage{Name: "ubuntu-2604-" + arch, ID: detail[0], Architecture: detail[1], Status: "READY"})
	}
	if path == prepProject && request.Method == http.MethodGet {
		list := make([]gce.FixtureImage, 0, len(cloud.images))
		for _, image := range cloud.images {
			list = append(list, image)
		}
		return reply(200, map[string]any{"items": list})
	}
	if path == prepProject && request.Method == http.MethodPost {
		var body struct {
			Name, SourceDisk, Architecture string
			Labels                         map[string]string
		}
		if json.Unmarshal(data, &body) != nil || request.URL.Query().Get("requestId") == "" {
			cloud.test.Fatal("invalid image insert")
		}
		name := strings.TrimPrefix(body.SourceDisk, "projects/worker-test/zones/us-central1-a/disks/")
		disk := cloud.disks[name]
		if disk == nil || !disk.stopped || cloud.vm[name] != nil || body.Labels["pulse-published"] != "" {
			cloud.test.Fatalf("image not created directly from exact stopped boot disk: %s", data)
		}
		id := cloud.seq()
		image := gce.FixtureImage{ID: id, Name: body.Name, SourceDiskID: disk.disk, Architecture: body.Architecture, Status: "READY", SelfLink: "https://compute.googleapis.com" + prepProject + "/" + body.Name, LabelFingerprint: "fixture-image", CreationTimestamp: time.Now().UTC().Format(time.RFC3339Nano), Labels: body.Labels}
		cloud.images[body.Name] = image
		cloud.inserts++
		return reply(200, operation("image-insert", prepProject+"/"+body.Name, id, ""))
	}
	if name, found := strings.CutPrefix(path, prepProject+"/"); found {
		name, suffix, _ := strings.Cut(name, "/")
		image, exists := cloud.images[name]
		if !exists {
			return reply(404, nil)
		}
		if suffix == "" && request.Method == http.MethodGet {
			return reply(200, image)
		}
		if suffix == "setLabels" && request.Method == http.MethodPost {
			var body struct {
				LabelFingerprint string
				Labels           map[string]string
			}
			if json.Unmarshal(data, &body) != nil || body.LabelFingerprint != image.LabelFingerprint || body.Labels["pulse-published"] != "verified-v1" || cloud.proofFailure != "" {
				cloud.test.Fatal("unsafe proof publication")
			}
			image.Labels = body.Labels
			cloud.images[name] = image
			cloud.publications++
			return reply(200, operation("publish", prepProject+"/"+name, image.ID, ""))
		}
	}
	if path == prepZone+"/instances" && request.Method == http.MethodPost {
		var body struct {
			Name, MachineType string
			Labels            map[string]string
			Disks             []struct {
				Boot, AutoDelete bool
				InitializeParams struct{ DiskName, SourceImage string }
			}
			NetworkInterfaces []struct {
				Subnetwork    string
				AccessConfigs []json.RawMessage
			}
			ServiceAccounts []struct {
				Email  string
				Scopes []string
			}
			Metadata struct{ Items []map[string]string }
		}
		if json.Unmarshal(data, &body) != nil || len(body.ServiceAccounts) != 1 || body.ServiceAccounts[0].Scopes == nil || len(body.ServiceAccounts[0].Scopes) != 0 || len(body.Disks) != 1 || !body.Disks[0].Boot || len(body.NetworkInterfaces) != 1 || len(body.NetworkInterfaces[0].AccessConfigs) != 0 || body.NetworkInterfaces[0].Subnetwork != "projects/worker-test/regions/us-central1/subnetworks/private" {
			cloud.test.Fatalf("unsafe guest launch request: %s", data)
		}
		values := map[string]string{}
		for _, item := range body.Metadata.Items {
			values[item["key"]] = item["value"]
		}
		if values["serial-port-enable"] != "FALSE" || values["pulse-endpoint"] != "" || values["pulse-bake-input"] != "" {
			cloud.test.Fatal("unexpected build guest transport")
		}
		vm := &prepVM{id: cloud.seq(), disk: cloud.seq(), name: body.Name, challenge: body.Labels["pulse-attempt"], account: body.ServiceAccounts[0].Email, phase: values["pulse-phase"], public: values["pulse-prepare-key"], metadata: body.Metadata.Items, autoDelete: body.Disks[0].AutoDelete}
		vm.arch = "amd64"
		if strings.Contains(body.MachineType, "/n4a-") {
			vm.arch = "arm64"
		}
		source := body.Disks[0].InitializeParams.SourceImage
		if vm.phase == "bake" {
			vm.source = map[string]string{"arm64": "81", "amd64": "82"}[vm.arch]
			vm.script = values["startup-script"]
			_, tail, found := strings.Cut(vm.script, "/opt/pulse-gce/tools/bin/node input.cjs '")
			argument, _, quoted := strings.Cut(tail, "'")
			var argv []json.RawMessage
			if !found || !quoted || vm.account != bakeAccount || vm.autoDelete || source != "projects/ubuntu-os-cloud/global/images/ubuntu-2604-"+vm.arch || json.Unmarshal([]byte(argument), &argv) != nil || len(argv) != 5 || json.Unmarshal(argv[2], &vm.manifest) != nil || json.Unmarshal(argv[4], &vm.objects) != nil || len(vm.objects) != 2 {
				cloud.test.Fatal("wrong bake identity, source, or input manifest")
			}
			for _, object := range vm.objects {
				if cloud.objects[object.Name] != object {
					cloud.test.Fatal("build manifest is not generation and digest pinned")
				}
			}
			var err error
			vm.key, err = gce.FixturePrepareKey()
			if err != nil {
				cloud.test.Fatal(err)
			}
			vm.nonce = strings.Repeat("ab", 16)
		} else if vm.phase == "canary" {
			name := strings.TrimPrefix(source, "projects/image-test/global/images/")
			image := cloud.images[name]
			if image.ID == "" || image.Labels["pulse-published"] != "" || !vm.autoDelete || vm.account != canaryAccount || len(cloud.objects) != 0 || values["startup-script"] != "" {
				cloud.test.Fatal("canary did not boot staged image on separate identity without Storage")
			}
			vm.source = image.ID
			var err error
			pub, err := base64.RawURLEncoding.DecodeString(vm.public)
			if err != nil {
				cloud.test.Fatal(err)
			}
			vm.key, err = gce.FixturePrepareKey()
			if err != nil {
				cloud.test.Fatal(err)
			}
			if len(pub) != 32 {
				cloud.test.Fatal("invalid canary public key")
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(fixtureRead(cloud.test, filepath.Join(os.Getenv("HOME"), "libexec", "pulse-gce", "pulse-gce-guest-"+vm.arch))))
			vm.proof, err = gce.FixtureCanaryRecord(pub, vm.challenge, digest, digest, vm.arch, func(audience string) string { return cloud.sign(vm, audience) })
			if err != nil {
				cloud.test.Fatal(err)
			}
		} else {
			cloud.test.Fatal("unexpected VM phase")
		}
		cloud.vm[vm.name], cloud.disks[vm.name] = vm, vm
		return reply(200, operation("insert-vm", prepZone+"/instances/"+vm.name, vm.id, "projects/worker-test/zones/us-central1-a"))
	}
	if tail, found := strings.CutPrefix(path, prepZone+"/instances/"); found {
		name, suffix, _ := strings.Cut(tail, "/")
		vm := cloud.vm[name]
		if vm == nil {
			return reply(404, nil)
		}
		switch request.Method + ":" + suffix {
		case "GET:":
			return reply(200, map[string]any{"id": vm.id, "labels": map[string]string{"pulse-attempt": vm.challenge}, "disks": []map[string]any{{"boot": true, "source": "projects/worker-test/zones/us-central1-a/disks/" + name, "autoDelete": vm.autoDelete}}, "serviceAccounts": []map[string]any{{"email": vm.account, "scopes": []string{}}}, "metadata": map[string]any{"fingerprint": "fixture-vm", "items": vm.metadata}})
		case "GET:serialPort":
			serial := vm.proof
			if vm.phase == "bake" {
				serial = "PULSE_GCE_BAKE_KEY_V1 " + vm.challenge + " " + vm.nonce + " " + gce.FixturePreparePublic(vm.key) + "\n"
				if vm.delivered {
					serial += "PULSE_GCE_BAKE_V1 " + vm.challenge + " " + vm.objects[0].Digest + " ready\n"
				}
			}
			return reply(200, map[string]string{"contents": serial, "next": strconv.Itoa(len(serial))})
		case "POST:setMetadata":
			var body struct {
				Fingerprint string
				Items       []map[string]string
			}
			if json.Unmarshal(data, &body) != nil || body.Fingerprint != "fixture-vm" || vm.phase != "bake" || bytes.Contains(data, []byte("download-only")) || bytes.Contains(data, []byte("preparation-adc")) {
				cloud.test.Fatal("invalid metadata input delivery")
			}
			for _, item := range body.Items {
				if item["key"] != "pulse-bake-input" {
					continue
				}
				binding := "bake:" + vm.challenge + ":" + vm.id + ":" + vm.nonce + ":" + vm.manifest
				decoded, err := gce.FixtureOpenPreparation(vm.key, vm.public, binding, item["value"])
				var envelope struct {
					Token   string
					Expires int64
				}
				if err != nil || json.Unmarshal(decoded, &envelope) != nil || envelope.Token != "download-only" || envelope.Expires <= time.Now().Unix() {
					cloud.test.Fatal("bake could not open scoped credential")
				}
				if _, err := gce.FixtureOpenPreparation(vm.key, vm.public, binding+"wrong", item["value"]); err == nil {
					cloud.test.Fatal("wrong bake binding accepted")
				}
				vm.delivered = true
				cloud.downloads += 2
			}
			return reply(200, operation("deliver", prepZone+"/instances/"+name, vm.id, "projects/worker-test/zones/us-central1-a"))
		case "POST:stop":
			if !vm.delivered {
				cloud.test.Fatal("stopped unready bake VM")
			}
			vm.stopped = true
			return reply(200, operation("stop", prepZone+"/instances/"+name, vm.id, "projects/worker-test/zones/us-central1-a"))
		case "DELETE:":
			delete(cloud.vm, name)
			if vm.autoDelete {
				delete(cloud.disks, name)
			}
			return reply(200, nil)
		}
	}
	if name, found := strings.CutPrefix(path, prepZone+"/disks/"); found {
		vm := cloud.disks[name]
		if vm == nil {
			return reply(404, nil)
		}
		if request.Method == http.MethodDelete {
			delete(cloud.disks, name)
			return reply(200, nil)
		}
		if request.Method == http.MethodGet {
			return reply(200, map[string]any{"id": vm.disk, "sourceImageId": vm.source, "labels": map[string]string{"pulse-attempt": vm.challenge}})
		}
	}
	cloud.test.Fatalf("unexpected Compute operation: %s %s", request.Method, path)
	return nil, nil
}

func (cloud *preparationCloud) sign(vm *prepVM, audience string) string {
	account := vm.account
	if cloud.proofFailure == "wrong-account" {
		account = bakeAccount
	}
	now := time.Now()
	instance := vm.id
	if cloud.proofFailure == "wrong-instance" {
		instance = "9999"
	}
	if cloud.proofFailure == "wrong-audience" {
		audience += "wrong"
	}
	if cloud.proofFailure == "expired" {
		now = now.Add(-time.Hour)
	}
	claims, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": audience, "exp": now.Add(time.Minute).Unix(), "iat": now.Unix(), "email": account, "email_verified": true,
		"google": map[string]any{"compute_engine": map[string]any{"project_id": "worker-test", "project_number": 1001, "instance_id": json.Number(instance), "zone": "us-central1-a"}}})
	base := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"fixture"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	hash := sha256.Sum256([]byte(base))
	signature, err := rsa.SignPKCS1v15(rand.Reader, cloud.key, crypto.SHA256, hash[:])
	if err != nil {
		cloud.test.Fatal(err)
	}
	if cloud.proofFailure == "unsigned" {
		signature[0] ^= 0xff
	}
	return base + "." + base64.RawURLEncoding.EncodeToString(signature)
}
