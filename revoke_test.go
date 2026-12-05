package inputeventsubsystem

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

// openAnyDevice opens an input device of the machine (nothing is read from it nor grabbed).
func openAnyDevice(t *testing.T) *Device {
	nodes, _ := filepath.Glob("/dev/input/event*")
	for _, node := range nodes {
		if dev, err := Open(node, 10); err == nil {
			return dev
		}
	}
	t.Skip("no input device can be opened")
	return nil
}

func fdClosed(fd int) bool {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return err == syscall.EBADF
}

func waitStopped(t *testing.T, dev *Device) {
	select {
	case <-dev.readersDone:
	case <-time.After(time.Second):
		t.Fatal("the reader is still blocked")
	}
}

func TestCloseWakesBlockedReaders(t *testing.T) {
	for name, read := range map[string]func(*Device){
		"UnsafeRead": func(d *Device) { d.UnsafeRead() },
		"Read":       func(d *Device) { d.Read() },
		"both":       func(d *Device) { d.UnsafeRead(); d.Read() },
	} {
		t.Run(name, func(t *testing.T) {
			dev := openAnyDevice(t)
			read(dev)
			// the readers are blocked in read
			time.Sleep(50 * time.Millisecond)
			assert.False(t, fdClosed(dev.fd))

			start := time.Now()
			assert.Nil(t, dev.Close())
			waitStopped(t, dev)
			assert.Less(t, time.Since(start), 100*time.Millisecond)
			assert.True(t, fdClosed(dev.fd))

			// a stop is not an error
			select {
			case err := <-dev.Error():
				t.Errorf("unexpected error %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			assert.Nil(t, dev.Close())
		})
	}
}

func TestCloseWithoutReader(t *testing.T) {
	dev := openAnyDevice(t)
	assert.Nil(t, dev.Close())
	waitStopped(t, dev)
	assert.True(t, fdClosed(dev.fd))
	assert.Nil(t, dev.Close())

	// a read started after Close does nothing
	dev.UnsafeRead()
	dev.Read()
}

/******************************************************************************
 * Events of a virtual device (needs a write access to /dev/uinput)
 *****************************************************************************/

const (
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	// a button that the desktop does not use
	btnTriggerHappy1 = 0x2c0
)

func virtualDevice(t *testing.T, name string) *os.File {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("no access to /dev/uinput")
	}
	t.Cleanup(func() {
		unix.IoctlSetInt(int(f.Fd()), uiDevDestroy, 0)
		f.Close()
	})

	assert.Nil(t, unix.IoctlSetInt(int(f.Fd()), uiSetEvBit, EV_KEY))
	assert.Nil(t, unix.IoctlSetInt(int(f.Fd()), uiSetKeyBit, btnTriggerHappy1))

	// struct uinput_user_dev: name[80], input_id, ff_effects_max, 4 x absinfo[64]
	setup := make([]byte, 80+8+4+4*64*4)
	copy(setup, name)
	_, err = f.Write(setup)
	assert.Nil(t, err)
	assert.Nil(t, unix.IoctlSetInt(int(f.Fd()), uiDevCreate, 0))
	return f
}

func openByName(t *testing.T, name string) *Device {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		nodes, _ := filepath.Glob("/dev/input/event*")
		for _, node := range nodes {
			if dev, err := Open(node, 10); err == nil {
				if dev.Name == name {
					return dev
				}
				dev.Close()
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("virtual device not found")
	return nil
}

func emit(t *testing.T, f *os.File, value int32) {
	for _, ev := range []Event{{Type: EV_KEY, Code: btnTriggerHappy1, Value: value}, {Type: EV_SYN, Code: SYN_REPORT}} {
		_, err := f.Write((*[unsafe.Sizeof(Event{})]byte)(unsafe.Pointer(&ev))[:])
		assert.Nil(t, err)
	}
}

func TestReadEvents(t *testing.T) {
	f := virtualDevice(t, "inputeventsubsystem test")
	dev := openByName(t, "inputeventsubsystem test")
	defer dev.Close()
	assert.Nil(t, dev.Grab(true))

	c := dev.UnsafeRead()
	emit(t, f, 1)
	select {
	case events := <-c:
		assert.Equal(t, EV_KEY, int(events[0].Type))
		assert.Equal(t, int32(1), events[0].Value)
		dev.UnsafeReadDone(events)
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
}
