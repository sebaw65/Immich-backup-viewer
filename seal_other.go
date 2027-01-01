//go:build !windows

package main

import "errors"

const canSeal = false

var errNoSeal = errors.New("only on Windows")

func sealBytes([]byte) ([]byte, error)   { return nil, errNoSeal }
func unsealBytes([]byte) ([]byte, error) { return nil, errNoSeal }
