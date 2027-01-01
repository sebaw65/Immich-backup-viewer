package main

import (
	"bytes"
	"testing"
)

func TestSeal(t *testing.T) {
	if !canSeal {
		t.Skip("only on Windows")
	}
	secret := []byte("klucz API ż")
	a, err := sealBytes(secret)
	if err != nil || bytes.Contains(a, secret) {
		t.Fatal(a, err)
	}
	if b, err := unsealBytes(a); err != nil || !bytes.Equal(b, secret) {
		t.Fatal(b, err)
	}
	a[len(a)/2] ^= 1
	if _, err := unsealBytes(a); err == nil {
		t.Error("a damaged secret was accepted")
	}
}
