package reviewprocess

import "golang.org/x/sys/unix"

// The Linux refusal fixtures also exercise the mount preparation on Darwin.
const sandboxDirectoryAccess = unix.O_RDONLY
