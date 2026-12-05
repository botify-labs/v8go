package v8go

import "unsafe"

// InternalRetainedValueCount is exported for testing only.
func (i *Isolate) InternalRetainedValueCount() int {
	return i.internalRetainedValueCount()
}

// InternalUnboundScriptCount is exported for testing only.
func (i *Isolate) InternalUnboundScriptCount() int {
	return i.internalUnboundScriptCount()
}

// Addr is exported for testing only: the address of the C++ script.
func (u *UnboundScript) Addr() uintptr {
	return uintptr(unsafe.Pointer(u.ptr))
}
