package pathutil

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The kernel returns an attrreference_t followed by a kauth_filesec ACL.
func checkACL(fd int, name string, private bool) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	const (
		headerSize  = 12
		fileSecSize = 44
		aceSize     = 24
		maxEntries  = 128
		permit      = 1
		kindMask    = 0xf
		writeRights = (1<<2 | 1<<4 | 1<<5 | 1<<6 | 1<<8 | 1<<10 | 1<<12 | 1<<13 | 1<<21 | 1<<23)
	)
	var buffer [headerSize + fileSecSize + maxEntries*aceSize]byte
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), 0, 0)
	if errno != 0 {
		return &os.PathError{Op: "read ACL", Path: name, Err: errno}
	}
	u32 := binary.NativeEndian.Uint32
	size, offset, length := int(u32(buffer[:4])), 4+int(int32(u32(buffer[4:8]))), int(u32(buffer[8:12]))
	invalid := fmt.Errorf("%s has invalid ACL metadata", name)
	if size < headerSize || size > len(buffer) || offset < headerSize || offset > size || length > size-offset {
		return invalid
	}
	if length == 0 {
		return nil
	}
	if length < fileSecSize || u32(buffer[offset:]) != 0x012cc16d {
		return invalid
	}
	count := u32(buffer[offset+36:])
	if count == ^uint32(0) {
		return nil
	}
	if count > uint32((length-fileSecSize)/aceSize) {
		return invalid
	}
	const readRights = 1<<1 | 1<<24 // READ_DATA and GENERIC_READ
	var owner []byte
	start := offset + fileSecSize
	for range count {
		entry := buffer[start : start+aceSize]
		start += aceSize
		flags, rights := u32(entry[16:]), u32(entry[20:])
		if flags&kindMask != permit || rights&writeRights == 0 && (!private || rights&readRights == 0) {
			continue
		}
		if owner == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			cmd := exec.CommandContext(ctx, "/usr/bin/dsmemberutil", "getuuid", "-u", strconv.Itoa(os.Geteuid()))
			cmd.Env = []string{}
			raw, err := cmd.Output()
			cancel()
			owner, _ = hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(string(raw)), "-", ""))
			if err != nil || len(owner) != 16 {
				return fmt.Errorf("%s: cannot verify runner ACL identity", name)
			}
		}
		if bytes.Equal(entry[:16], owner) {
			continue
		}
		if rights&writeRights != 0 {
			return fmt.Errorf("%s has an ACL granting write access outside the runner account", name)
		}
		return fmt.Errorf("%s has an ACL granting read access outside the runner account", name)
	}
	return nil
}
