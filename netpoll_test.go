package inputeventsubsystem

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

// pipeDevice: a device on the read end of a non blocking pipe, in the netpoller like an evdev file.
func pipeDevice(t *testing.T) (*Device, *os.File) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		t.Fatal(err)
	}
	w := os.NewFile(uintptr(p[1]), "w")
	t.Cleanup(func() { w.Close() })

	dev := &Device{
		fd:              p[0],
		File:            os.NewFile(uintptr(p[0]), "r"),
		eventchan:       make(chan []*Event, 10),
		unsafeeventchan: make(chan []Event, 10),
		errorchan:       make(chan error),
		stop:            make(chan struct{}),
		readersDone:     make(chan struct{}),
	}
	var err error
	if dev.rawconn, err = dev.File.SyscallConn(); err != nil {
		t.Fatal(err)
	}
	return dev, w
}

func TestNetpollRead(t *testing.T) {
	dev, w := pipeDevice(t)
	c := dev.UnsafeRead()

	var ev [deviceinputeventsize]byte
	binary.LittleEndian.PutUint16(ev[sizetimeval:], EV_KEY)
	binary.LittleEndian.PutUint16(ev[sizetimeval+2:], 30)
	binary.LittleEndian.PutUint32(ev[sizetimeval+4:], 1)

	for i := 0; i < 3; i++ {
		_, err := w.Write(ev[:])
		assert.Nil(t, err)
		select {
		case events := <-c:
			if assert.Len(t, events, 1) {
				assert.Equal(t, uint16(EV_KEY), events[0].Type)
				assert.Equal(t, uint16(30), events[0].Code)
				assert.Equal(t, int32(1), events[0].Value)
			}
			dev.UnsafeReadDone(events)
		case <-time.After(time.Second):
			t.Fatal("no event")
		}
	}

	// Close wakes the read waiting in the netpoller, without error
	assert.Nil(t, dev.Close())
	waitStopped(t, dev)
	assert.True(t, fdClosed(dev.fd))
	select {
	case err := <-dev.Error():
		t.Errorf("unexpected error %v", err)
	case <-time.After(150 * time.Millisecond):
	}
}
