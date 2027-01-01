//go:build !js

// Package ffi calls C for the packages that build on every target: through
// purego, and on the web, where no library opens, not at all. A package that
// builds for one system only imports purego itself.
package ffi

import "github.com/ebitengine/purego"

// RegisterFunc is purego.RegisterFunc.
func RegisterFunc(fptr any, cfn uintptr) { purego.RegisterFunc(fptr, cfn) }

// RegisterLibFunc is purego.RegisterLibFunc.
func RegisterLibFunc(fptr any, handle uintptr, name string) {
	purego.RegisterLibFunc(fptr, handle, name)
}

// SyscallN is purego.SyscallN.
func SyscallN(fn uintptr, args ...uintptr) (r1, r2, err uintptr) { return purego.SyscallN(fn, args...) }

// NewCallback is purego.NewCallback.
func NewCallback(fn any) uintptr { return purego.NewCallback(fn) }
