package pulsegce

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
)

type FixtureImage = restImage
type FixtureBuildObject = buildObject

var FixturePrepareKey = prepareKey
var FixturePreparePublic = preparePublic
var FixtureOpenPreparation = openPreparation

func FixtureCanaryRecord(public []byte, challenge, digest, guestDigest, arch string, sign func(string) string) (string, error) {
	report, _ := json.Marshal(canaryEvidence{Arch: arch, Digest: digest, GuestDigest: guestDigest, Release: "26.04", Contract: imageContract,
		CPUMillis: 1800, MemoryBytes: 2 << 30, ScratchBytes: 25 << 30, Tools: map[string]string{
			"bash": "fixture", "uname": "fixture", "git": "fixture", "curl": "fixture", "jq": "fixture", "tar": "fixture", "gzip": "fixture",
			"xz": "fixture", "unzip": "fixture", "ssh": "fixture", "nix": "fixture", "go": "fixture", "node": "fixture", "pnpm": "fixture", "python3": "fixture", "uv": "fixture", "c2j": "fixture",
		}})
	proof, _ := json.Marshal(sealedCanary{Report: report, Token: sign(canaryAudience(challenge, report))})
	guest, err := prepareKey()
	if err != nil {
		return "", err
	}
	sealed, err := sealPreparation(guest, prepareEncoding.EncodeToString(public), "canary:"+challenge, proof)
	return readinessPrefix + " " + challenge + " " + preparePublic(guest) + " " + sealed + "\n", err
}

func FixtureVerifyProof(key *ecdh.PrivateKey, challenge, instance, account, record string) error {
	builder := NativeBuilder{identity: GoogleIdentity{requireFresh: true}, guestDigest: map[string]string{"amd64": "guest-digest"}}
	_, err := builder.verifyCanary(context.Background(), preparationResource{Challenge: challenge, InstanceID: instance, Scope: Scope{Project: "worker-test", ProjectNumber: "1001", Zone: "us-central1-a", GuestAccount: account}}, key, record, "amd64", "c2j-digest")
	return err
}
