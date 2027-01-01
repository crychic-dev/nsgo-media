package ffi

// On the web no library opens, so nothing has a C function to call: the
// calls that need one panic, and a callback is none.

const noC = "ffi: there is no C to call on the web"

func RegisterFunc(any, uintptr) { panic(noC) }

func RegisterLibFunc(any, uintptr, string) { panic(noC) }

func SyscallN(uintptr, ...uintptr) (r1, r2, err uintptr) { panic(noC) }

// NewCallback gives 0: C never calls it.
func NewCallback(any) uintptr { return 0 }
