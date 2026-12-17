package pulsegce

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

const maxPrepareRecord = 48 << 10
const sealInfo = "pulse-gce-prepare-v1"

var prepareEncoding = base64.RawURLEncoding

func prepareKey() (*ecdh.PrivateKey, error) { return ecdh.X25519().GenerateKey(rand.Reader) }

func preparePublic(private *ecdh.PrivateKey) string {
	return prepareEncoding.EncodeToString(private.PublicKey().Bytes())
}

func prepareAEAD(private *ecdh.PrivateKey, publicText string) (cipher.AEAD, error) {
	publicBytes, err := prepareEncoding.DecodeString(publicText)
	if err != nil {
		return nil, errors.New("invalid preparation public key")
	}
	public, err := ecdh.X25519().NewPublicKey(publicBytes)
	if err != nil {
		return nil, errors.New("invalid preparation public key")
	}
	shared, err := private.ECDH(public)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, shared, nil, sealInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealPreparation(private *ecdh.PrivateKey, public, binding string, payload []byte) (string, error) {
	aead, err := prepareAEAD(private, public)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return prepareEncoding.EncodeToString(aead.Seal(nonce, nonce, payload, []byte(binding))), nil
}

func openPreparation(private *ecdh.PrivateKey, public, binding, record string) ([]byte, error) {
	if len(record) > maxPrepareRecord {
		return nil, errors.New("oversized preparation record")
	}
	aead, err := prepareAEAD(private, public)
	if err != nil {
		return nil, err
	}
	wire, err := prepareEncoding.DecodeString(record)
	if err != nil || len(wire) <= aead.NonceSize()+aead.Overhead() {
		return nil, errors.New("malformed preparation record")
	}
	return aead.Open(nil, wire[:aead.NonceSize()], wire[aead.NonceSize():], []byte(binding))
}

func canaryAudience(challenge string, report []byte) string {
	digest := sha256.Sum256(report)
	return "urn:pulse-gce:canary:v2:" + challenge + ":" + prepareEncoding.EncodeToString(digest[:])
}

type sealedCanary struct {
	Report []byte
	Token  string
}
