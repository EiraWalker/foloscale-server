// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package storage

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"os"
	"strconv"
	"strings"
)

const sealedHubCredential = "foloscale:aes-gcm:v1:"

func hubCredentialCipher() (cipher.AEAD, error) {
	configured := strings.TrimSpace(os.Getenv("FOLO_RSSHUB_ENCRYPTION_KEY"))
	if configured == "" {
		return nil, nil
	}
	key, err := base64.StdEncoding.DecodeString(configured)
	if err != nil || len(key) != 32 {
		return nil, errors.New("FOLO_RSSHUB_ENCRYPTION_KEY must be a base64-encoded 32-byte key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func hubCredentialContext(user int64, base string) []byte {
	return []byte(strconv.FormatInt(user, 10) + ":" + base)
}

func protectHubCredential(user int64, base, key string) (string, error) {
	if key == "" {
		return "", nil
	}
	aead, err := hubCredentialCipher()
	if err != nil {
		return "", err
	}
	if aead == nil {
		if strings.HasPrefix(key, sealedHubCredential) {
			return "", errors.New("invalid RSSHub access key")
		}
		return key, nil
	}
	protected := aead.Seal(nil, nil, []byte(key), hubCredentialContext(user, base))
	return sealedHubCredential + base64.RawStdEncoding.EncodeToString(protected), nil
}

func restoreHubCredential(user int64, base, stored string) (string, error) {
	if !strings.HasPrefix(stored, sealedHubCredential) {
		return stored, nil
	}
	aead, err := hubCredentialCipher()
	if err != nil {
		return "", err
	}
	if aead == nil {
		return "", errors.New("RSSHub credential encryption key is unavailable")
	}
	protected, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, sealedHubCredential))
	if err != nil {
		return "", errors.New("invalid stored RSSHub credential")
	}
	plaintext, err := aead.Open(nil, nil, protected, hubCredentialContext(user, base))
	if err != nil {
		return "", errors.New("stored RSSHub credential could not be decrypted")
	}
	return string(plaintext), nil
}
