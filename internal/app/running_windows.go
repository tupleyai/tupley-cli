package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// agentPrograms can be a coding agent. No other process is opened.
var agentPrograms = []string{"claude.exe", "codex.exe", "node.exe", "bun.exe"}

// agentProcesses lists the processes whose command line starts a coding agent. Those
// of other users cannot be opened and are left out.
func agentProcesses(ctx context.Context) (out []process) {
	list, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(list)
	e := windows.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(list, &e); err == nil && ctx.Err() == nil; err = windows.Process32Next(list, &e) {
		if !slices.Contains(agentPrograms, strings.ToLower(windows.UTF16ToString(e.ExeFile[:]))) {
			continue
		}
		line, dir, err := inspect(e.ProcessID)
		if err == nil && agentName(line) != "" {
			out = append(out, process{strconv.Itoa(int(e.ProcessID)), line, dir})
		}
	}
	return out
}

// inspect reads the command line and the working directory of a process from its
// memory, where Windows keeps them. Addresses in there are numbers, not pointers, so
// that Go does not take them for its own.
func inspect(pid uint32) (line, dir string, err error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return "", "", err
	}
	defer windows.CloseHandle(h)
	// PROCESS_BASIC_INFORMATION is six words, and the second one is the address of the
	// PEB. For a 32-bit process it is that of its 64-bit half, which has the same.
	var basic [6]uintptr
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&basic), uint32(unsafe.Sizeof(basic)), nil); err != nil {
		return "", "", err
	}
	if basic[1] == 0 {
		return "", "", errors.New("no PEB")
	}
	var params uintptr
	if err := readMemory(h, basic[1]+unsafe.Offsetof(windows.PEB{}.ProcessParameters), unsafe.Pointer(&params), unsafe.Sizeof(params)); err != nil {
		return "", "", err
	}
	if line, err = readString(h, params+unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.CommandLine)); err != nil {
		return "", "", err
	}
	// It ends with a backslash there. DosPath is the first field of CurrentDirectory.
	if dir, err = readString(h, params+unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.CurrentDirectory)); err != nil {
		return "", "", err
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	return line, dir, nil
}

// readString reads a UNICODE_STRING of another process and what it points to.
func readString(h windows.Handle, at uintptr) (string, error) {
	var s struct {
		length, max uint16 // in bytes
		buffer      uintptr
	}
	if err := readMemory(h, at, unsafe.Pointer(&s), unsafe.Sizeof(s)); err != nil {
		return "", err
	}
	if s.length < 2 {
		return "", nil
	}
	text := make([]uint16, s.length/2)
	if err := readMemory(h, s.buffer, unsafe.Pointer(&text[0]), uintptr(len(text))*2); err != nil {
		return "", err
	}
	return windows.UTF16ToString(text), nil
}

func readMemory(h windows.Handle, at uintptr, to unsafe.Pointer, size uintptr) error {
	var n uintptr
	if err := windows.ReadProcessMemory(h, at, (*byte)(to), size, &n); err != nil {
		return err
	}
	if n != size {
		return errors.New("short read")
	}
	return nil
}
