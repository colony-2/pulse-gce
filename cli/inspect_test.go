package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gce "github.com/colony-2/pulse-gce"
)

type failingImageSelector struct{}

func (failingImageSelector) Resolve(context.Context, string) (string, error) {
	return "", errors.New("remote contains SENTINEL")
}

func TestImagesReportsSanitizedFailureWithNoActivePair(test *testing.T) {
	directory := filepath.Join(test.TempDir(), "owner")
	store, err := gce.OpenStore(directory, gce.StoreOptions{})
	if err != nil {
		test.Fatal(err)
	}
	_, err = gce.Prepare(context.Background(), store, failingImageSelector{}, nil, gce.Preparation{Selector: "SENTINEL", LockDigest: strings.Repeat("0", 64), PerGuestLimit: time.Second})
	if err == nil {
		test.Fatal("selector should have failed")
	}
	if err := store.Close(); err != nil {
		test.Fatal(err)
	}
	for _, jsonOutput := range []bool{true, false} {
		var stdout, stderr bytes.Buffer
		root := NewCommand()
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{"--state-dir", directory, "images", "--json=" + map[bool]string{true: "true", false: "false"}[jsonOutput]})
		if err := root.ExecuteContext(context.Background()); err != nil || bytes.Contains(stdout.Bytes(), []byte("SENTINEL")) || stderr.Len() != 0 {
			test.Fatalf("images inspection failed: stdout=%q stderr=%q %v", &stdout, &stderr, err)
		}
		if jsonOutput {
			var report imageReport
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.Images == nil || len(report.Images) != 0 || report.LastFailure == nil || report.LastFailure.Stage != "resolve_c2j" {
				test.Fatalf("unexpected image report: %+v %v", report, err)
			}
		} else if !strings.Contains(stdout.String(), "resolve_c2j") || !strings.Contains(stdout.String(), "could not resolve a verified immutable commit") {
			test.Fatalf("unexpected text image report: %s", &stdout)
		}
	}
}

func TestCLIWorkerOffsetCountsBothStreamsBeforeFiltering(test *testing.T) {
	directory := filepath.Join(test.TempDir(), "owner")
	store, err := gce.OpenStore(directory, gce.StoreOptions{})
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	fixture, err := sql.Open("sqlite", filepath.Join(directory, "owner.sqlite"))
	if err != nil {
		test.Fatal(err)
	}
	defer fixture.Close()
	now := time.Now().UnixNano()
	attempt, _ := json.Marshal(gce.Attempt{LaunchID: "attempt"})
	if _, err := fixture.Exec(`INSERT INTO attempts(id,body,created,next_seq,next_byte,finalized) VALUES('attempt',?,?,5,5,?)`, attempt, now, now); err != nil {
		test.Fatal(err)
	}
	records := []struct {
		kind   string
		offset int
		data   []byte
	}{{"launch", 0, []byte("started with formatting overhead")}, {"stdout", 0, []byte{65, 0}}, {"stderr", 2, []byte{255, 66, 67}}, {"launch", 5, []byte("exited 9")}}
	for index, record := range records {
		if _, err := fixture.Exec(`INSERT INTO records(id,seq,timestamp,source,data,size,cost,worker_start) VALUES('attempt',?,?,?,?,?,?,?)`, index+1, now, record.kind, record.data, len(record.data), len(record.data)+64, record.offset); err != nil {
			test.Fatal(err)
		}
	}
	run := func(arguments ...string) ([]byte, []byte, error) {
		var stdout, stderr bytes.Buffer
		root := NewCommand()
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs(append([]string{"--state-dir", directory, "logs", "attempt"}, arguments...))
		err := root.ExecuteContext(context.Background())
		return stdout.Bytes(), stderr.Bytes(), err
	}
	for _, testCase := range []struct {
		arguments []string
		want      []byte
	}{{[]string{"--stream=all"}, []byte{65, 0, 255, 66, 67}}, {[]string{"--stream=stderr", "--offset=3", "--follow"}, []byte{66, 67}}, {[]string{"--stream=stdout", "--offset=1"}, []byte{0}}, {[]string{"--stream=stdout", "--offset=3"}, []byte{}}} {
		stdout, stderr, err := run(testCase.arguments...)
		if err != nil || len(stderr) != 0 || !bytes.Equal(stdout, testCase.want) {
			test.Fatalf("%v: got bytes %x stderr %q, error %v", testCase.arguments, stdout, stderr, err)
		}
	}
	stdout, stderr, err := run("--json", "--offset=3")
	if err != nil || len(stderr) != 0 || !bytes.Contains(stdout, []byte(`"Data":"QkM="`)) {
		test.Fatalf("binary safe JSON: %q %q %v", stdout, stderr, err)
	}
}
