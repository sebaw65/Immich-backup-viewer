//go:build !windows

package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/zalando/go-keyring"
)

// macOS and Linux have a password store instead of an encryption call for the signed-in user. It keeps
// one random key, which encrypts the API keys in duplicates.json: the Keychain on macOS, and the
// Secret Service (GNOME Keyring, KWallet, KeePassXC) on Linux.

const sealService, sealUser = "Backup Viewer for Immich", "encryption key"

// sealKey returns the key from the password store. The store may ask the user to unlock it.
func sealKey(create bool) ([]byte, error) {
	text, err := keyring.Get(sealService, sealUser)
	if errors.Is(err, keyring.ErrNotFound) && create {
		key := make([]byte, 32)
		rand.Read(key)
		if err := keyring.Set(sealService, sealUser, base64.StdEncoding.EncodeToString(key)); err != nil {
			return nil, fmt.Errorf("%w: %v", errNoStore, err)
		}
		return key, nil
	} else if err != nil {
		return nil, fmt.Errorf("%w: %v", errNoStore, err)
	}
	return base64.StdEncoding.DecodeString(text)
}

func sealer(create bool) (cipher.AEAD, error) {
	key, err := sealKey(create)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func sealBytes(b []byte) ([]byte, error) {
	c, err := sealer(true)
	if err != nil {
		return nil, err
	}
	return c.Seal(nil, nil, b, nil), nil
}

func unsealBytes(b []byte) ([]byte, error) {
	c, err := sealer(false)
	if err != nil {
		return nil, err
	}
	return c.Open(nil, nil, b, nil)
}
