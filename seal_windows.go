package main

import (
	"errors"
	"syscall"
	"unsafe"
)

// Windows encrypts with a key that belongs to the signed-in Windows user (DPAPI), so a copied file
// is useless on another computer or under another user name.

const canSeal = true

var (
	crypt32       = syscall.NewLazyDLL("crypt32.dll")
	procProtect   = crypt32.NewProc("CryptProtectData")
	procUnprotect = crypt32.NewProc("CryptUnprotectData")
	procLocalFree = syscall.NewLazyDLL("kernel32.dll").NewProc("LocalFree")
)

type dataBlob struct {
	size uint32
	data *byte
}

func dpapi(proc *syscall.LazyProc, in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, errors.New("nothing to encrypt")
	}
	const uiForbidden = 1
	from, to := dataBlob{uint32(len(in)), &in[0]}, dataBlob{}
	ok, _, err := proc.Call(uintptr(unsafe.Pointer(&from)), 0, 0, 0, 0, uiForbidden, uintptr(unsafe.Pointer(&to)))
	if ok == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(to.data)))
	return append([]byte(nil), unsafe.Slice(to.data, to.size)...), nil
}

func sealBytes(b []byte) ([]byte, error)   { return dpapi(procProtect, b) }
func unsealBytes(b []byte) ([]byte, error) { return dpapi(procUnprotect, b) }
