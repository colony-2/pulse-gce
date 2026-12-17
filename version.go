package pulsegce

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const C2JRemote = "https://github.com/colony-2/c2j.git"
const BundledCommit = "16a70afc05294f99fb8badbd605d6bb3f6dacda4"

var stableRelease = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

type GitResolver struct {
	Remote  string
	Tool    string
	GoTool  string
	Timeout time.Duration
}

func (resolver GitResolver) Resolve(ctx context.Context, selector string) (string, error) {
	if selector == "" || selector == "bundled" {
		return BundledCommit, nil
	}
	if commitPattern.MatchString(selector) {
		return selector, nil
	}
	remote := resolver.Remote
	git := resolver.Tool
	if git == "" {
		git = "git"
	}
	if remote == "" {
		remote = C2JRemote
	}
	timeout := resolver.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if selector == "main" {
		const ref = "refs/heads/main"
		data, err := exec.CommandContext(ctx, git, "ls-remote", "--exit-code", remote, ref).Output()
		if err != nil {
			return "", errors.New("could not resolve c2j refs/heads/main")
		}
		entries := strings.Split(strings.TrimSpace(string(data)), "\n")
		fields := strings.Fields(entries[0])
		if len(entries) != 1 || len(fields) != 2 || fields[1] != ref || !commitPattern.MatchString(fields[0]) {
			return "", errors.New("invalid c2j main ref response")
		}
		return fields[0], nil
	}
	if selector != "latest" && (!semver.IsValid(selector) || strings.ContainsAny(selector, "/\\ \t\r\n")) {
		return "", errors.New("unsupported c2j version selector")
	}
	ref := "refs/tags/" + selector
	args := []string{"ls-remote", "--exit-code", "--tags", remote, ref, ref + "^{}"}
	if selector == "latest" {
		args = []string{"ls-remote", "--exit-code", "--tags", remote, "v*"}
	}
	if data, err := exec.CommandContext(ctx, git, args...).Output(); err == nil {
		tags := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || !strings.HasPrefix(fields[1], "refs/tags/") || !commitPattern.MatchString(fields[0]) {
				return "", errors.New("invalid c2j release ref response")
			}
			tags[fields[1]] = fields[0]
		}
		if selector == "latest" {
			var best string
			for name := range tags {
				version := strings.TrimPrefix(name, "refs/tags/")
				if stableRelease.MatchString(version) && semver.Compare(version, best) > 0 {
					best = version
				}
			}
			if best == "" {
				return "", errors.New("no stable c2j release found")
			}
			ref = "refs/tags/" + best
		}
		if hash := tags[ref+"^{}"]; hash != "" {
			return hash, nil
		}
		if hash := tags[ref]; hash != "" {
			return hash, nil
		}
	}
	if selector != "latest" && remote == C2JRemote {
		compiler := resolver.GoTool
		if compiler == "" {
			compiler = "go"
		}
		command := exec.CommandContext(ctx, compiler, "mod", "download", "-json", "github.com/colony-2/c2j@"+selector)
		command.Env = append(command.Environ(), "GOPROXY=direct", "GOWORK=off")
		if data, err := command.Output(); err == nil {
			var result struct{ Origin struct{ URL, Hash string } }
			if json.Unmarshal(data, &result) == nil && strings.TrimSuffix(result.Origin.URL, ".git") == strings.TrimSuffix(C2JRemote, ".git") && commitPattern.MatchString(result.Origin.Hash) {
				return result.Origin.Hash, nil
			}
		}
	}
	return "", errors.New("could not resolve c2j release to an exact commit")
}
