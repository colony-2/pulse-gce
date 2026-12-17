package pulsegce

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"time"
)

type Profile struct {
	Base    string `json:"base"`
	Arch    string `json:"arch"`
	Family  string `json:"ubuntu_family"`
	Machine string `json:"machine"`
	DiskGiB int64  `json:"disk_gib"`
}

func Profiles() []Profile {
	return []Profile{
		{"ubuntu-26.04-arm64", "arm64", "ubuntu-2604-lts-arm64", "n4a-highcpu-2", 30},
		{"ubuntu-26.04-amd64", "amd64", "ubuntu-2604-lts-amd64", "n4d-highcpu-2", 30},
	}
}

type ImageRef struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	ID      string `json:"id"`
}

type VerifiedImage struct {
	Profile
	Image        ImageRef          `json:"image"`
	Ubuntu       ImageRef          `json:"ubuntu"`
	Commit       string            `json:"c2j_commit"`
	Digest       string            `json:"c2j_sha256"`
	BuildKey     string            `json:"build_key"`
	CPUMillis    int64             `json:"cpu_millis"`
	MemoryBytes  int64             `json:"memory_bytes"`
	ScratchBytes int64             `json:"scratch_bytes"`
	Tools        map[string]string `json:"tools"`
	Capabilities []string          `json:"capabilities"`
	VerifiedAt   time.Time         `json:"verified_at"`
}

var (
	commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	numericID     = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	resourceName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

func (ref ImageRef) valid() bool {
	return resourceName.MatchString(ref.Project) && resourceName.MatchString(ref.Name) && numericID.MatchString(ref.ID)
}

type BuildInput struct {
	Profile      Profile
	Ubuntu       ImageRef
	Commit       string
	LockDigest   string
	BinaryDigest string
	Key          string
}

func (input BuildInput) CacheKey() string {
	input.Key = ""
	data, _ := json.Marshal(input)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type VersionResolver interface {
	Resolve(context.Context, string) (string, error)
}
