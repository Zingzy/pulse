//go:build linux && cgo

package gpu

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>

static int pulse_probe_dlopen(const char *soname, const char *symbol) {
	void *handle = dlopen(soname, RTLD_LAZY | RTLD_LOCAL);
	if (!handle) {
		return 0;
	}
	int ok = 1;
	if (symbol && symbol[0] != '\0') {
		dlerror();
		void *sym = dlsym(handle, symbol);
		if (!sym) {
			ok = 0;
		}
	}
	dlclose(handle);
	return ok;
}
*/
import "C"

import "unsafe"

func probeSharedLibrary(soname, symbol string) (bool, string) {
	cName := C.CString(soname)
	defer C.free(unsafe.Pointer(cName))
	cSym := C.CString(symbol)
	defer C.free(unsafe.Pointer(cSym))

	if C.pulse_probe_dlopen(cName, cSym) != 0 {
		return true, "dlopen+dlsym ok"
	}
	return false, "dlopen/dlsym not found"
}
