// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

//go:build unix

package export

import (
	"fmt"
	"os"
	"syscall"
)

// tighten removes group and other access from f, whose metadata is info, through the open handle.
// It only clears bits and never changes an owner.
//
// A file that does not belong to dirOwner, the owner of the install directory, is left as it is
// and named in the warning: once tightened, the account that runs Compose could not read it.
func tighten(f *os.File, info os.FileInfo, dirOwner uint32) (changed bool, warning string, err error) {
	before := info.Mode().Perm()
	after := before &^ 0o077
	if after == before {
		return false, "", nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, "", fmt.Errorf("reading the owner of %s: no ownership information", info.Name())
	}
	if st.Uid != dirOwner {
		return false, fmt.Sprintf("%s belongs to user %d and the install directory to user %d; its mode stays %04o, so other accounts may read it",
			info.Name(), st.Uid, dirOwner, before), nil
	}
	if err := f.Chmod(after); err != nil {
		return false, "", fmt.Errorf("removing group and other access from %s: %w", info.Name(), err)
	}
	return true, "", nil
}
