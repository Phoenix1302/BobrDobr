//go:build windows

package gui

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procOpenClipboard    = moduser32.NewProc("OpenClipboard")
	procCloseClipboard   = moduser32.NewProc("CloseClipboard")
	procEmptyClipboard   = moduser32.NewProc("EmptyClipboard")
	procSetClipboardData = moduser32.NewProc("SetClipboardData")
	procGetClipboardData = moduser32.NewProc("GetClipboardData")

	procGlobalAlloc  = modkernel32.NewProc("GlobalAlloc")
	procGlobalLock   = modkernel32.NewProc("GlobalLock")
	procGlobalUnlock = modkernel32.NewProc("GlobalUnlock")
	procGlobalFree   = modkernel32.NewProc("GlobalFree")
	procGlobalSize   = modkernel32.NewProc("GlobalSize")
	procMoveMemory   = modkernel32.NewProc("RtlMoveMemory")
)

const (
	CF_UNICODETEXT = 13
	GMEM_MOVEABLE  = 0x0002
)

// SetClipboardText sets the system clipboard content to the provided text using Win32 API.
func SetClipboardText(text string) error {
	utf16, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}

	if activeGUIInstance == nil {
		return fmt.Errorf("clipboard window unavailable")
	}
	activeGUIInstance.mu.Lock()
	w := activeGUIInstance.window
	if w == nil {
		activeGUIInstance.mu.Unlock()
		return fmt.Errorf("clipboard window unavailable")
	}
	hwnd := uintptr(w.Window())
	activeGUIInstance.mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, _, errOpen := procOpenClipboard.Call(hwnd)
	if r == 0 {
		return fmt.Errorf("failed to open clipboard: %w", errOpen)
	}
	defer procCloseClipboard.Call()

	bytesLen := uintptr(len(utf16) * 2)
	hMem, _, errAlloc := procGlobalAlloc.Call(GMEM_MOVEABLE, bytesLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed: %w", errAlloc)
	}

	defer func() {
		if hMem != 0 {
			procGlobalFree.Call(hMem)
		}
	}()
	ptr, _, errLock := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return fmt.Errorf("GlobalLock failed: %w", errLock)
	}

	procMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&utf16[0])), bytesLen)

	procGlobalUnlock.Call(hMem)
	if ok, _, err := procEmptyClipboard.Call(); ok == 0 {
		return fmt.Errorf("EmptyClipboard failed: %w", err)
	}

	r, _, errSet := procSetClipboardData.Call(CF_UNICODETEXT, hMem)
	if r == 0 {
		return fmt.Errorf("SetClipboardData failed: %w", errSet)
	}

	hMem = 0 // Clipboard now owns the allocation.
	return nil
}

// GetClipboardText reads plain text from Windows clipboard using Win32 API.
func GetClipboardText() string {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, _, _ := procOpenClipboard.Call(0)
	if r == 0 {
		return ""
	}
	defer procCloseClipboard.Call()

	hMem, _, _ := procGetClipboardData.Call(CF_UNICODETEXT)
	if hMem == 0 {
		return ""
	}

	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return ""
	}
	defer procGlobalUnlock.Call(hMem)

	size, _, _ := procGlobalSize.Call(hMem)
	if size < 2 || size > 16<<20 {
		return ""
	}
	text := make([]uint16, size/2)
	procMoveMemory.Call(uintptr(unsafe.Pointer(&text[0])), ptr, uintptr(len(text)*2))
	return windows.UTF16ToString(text)
}
