package inputeventsubsystem

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type AbsInfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

func (a *AbsInfo) Unpack(data []byte) {

	//very important , we used basic read . Read with a struct use reflection and are very slow

	buf := bytes.NewBuffer(data)
	binary.Read(buf, binary.LittleEndian, &a.Value)
	binary.Read(buf, binary.LittleEndian, &a.Minimum)
	binary.Read(buf, binary.LittleEndian, &a.Maximum)
	binary.Read(buf, binary.LittleEndian, &a.Fuzz)
	binary.Read(buf, binary.LittleEndian, &a.Flat)
	binary.Read(buf, binary.LittleEndian, &a.Resolution)
}

type Device struct {
	Fn              string   // path to input device (devnode)
	File            *os.File // an open file handle to the input device (pollable: do not call Fd, it sets the fd blocking)
	fd              int
	rawconn         syscall.RawConn
	DriverVersion   uint32
	bus             uint16
	VendorID        uint16
	ProductID       uint16
	Version         uint16
	Name            string
	Phy             string
	Capabilities    map[int]map[int]string
	Absinfos        map[int]AbsInfo
	eventchan       chan []*Event
	unsafeeventchan chan []Event
	errorchan       chan error
	stopped         int32

	// the reads wait in the netpoller of Go: no P is kept by a blocked read, the goroutine woken by
	// a batch runs at once (a blocking read kept the P, the woken goroutine waited for sysmon, up to
	// 10 ms). Close wakes the reads, and the runtime closes the fd once no read uses it.
	mu      sync.Mutex
	readers int
	closed  bool
	// closed by Close: a reader blocked on its channel gives up the batch
	stop chan struct{}
	// closed when the device is closed and its readers stopped (tests)
	readersDone chan struct{}
}

func (e *Device) String() string {
	return fmt.Sprintf("%s: bus 0x%x vendor 0x%x product 0x%x version 0x%x\n", e.Name, e.bus, e.VendorID, e.ProductID, e.VendorID)
}

// Open an evdev input device.
func Open(devnode string, buffersize int) (*Device, error) {

	var dev Device
	dev.Fn = devnode

	// non blocking: the file is registered in the netpoller (os.NewFile)
	f, err := unix.Open(dev.Fn, syscall.O_CLOEXEC|syscall.O_RDWR|syscall.O_NONBLOCK, 0666)

	if err != nil {
		return nil, err
	}

	dev.fd = f
	dev.stop = make(chan struct{})
	dev.readersDone = make(chan struct{})

	if dev.DriverVersion, err = IoctlInputVersion(dev.fd); err != nil {

		dev.DriverVersion = 0
		defer syscall.Close(dev.fd)
		return nil, ErrDriverVersion
	}

	if dev.bus, dev.VendorID, dev.ProductID, dev.Version, err = IoctlInputID(dev.fd); err != nil {
		defer syscall.Close(dev.fd)
		return nil, ErrDeviceInformation
	}

	dev.eventchan = make(chan []*Event, buffersize)
	dev.unsafeeventchan = make(chan []Event, buffersize)
	dev.errorchan = make(chan error)

	dev.Name, _ = IoctlInputName(dev.fd)
	dev.Phy, _ = IoctlInputPhys(dev.fd)

	var evbits []byte

	if evbits, err = IoctlInputBit(dev.fd, 0, EV_MAX); err != nil {
		defer syscall.Close(dev.fd)
		return nil, ErrEvBits

	}

	dev.Capabilities = make(map[int]map[int]string)
	dev.Absinfos = make(map[int]AbsInfo)

	for evtype := 0; evtype < EV_MAX; evtype++ {
		if evbits[evtype/8]&(1<<uint(evtype%8)) != 0 {

			dev.Capabilities[evtype] = make(map[int]string)

			if evtype == EV_KEY {

				var codebits []byte

				if codebits, err = IoctlInputBit(dev.fd, evtype, KEY_MAX); err == nil {

					for evcode := 0; evcode < KEY_MAX; evcode++ {
						if codebits[evcode/8]&(1<<uint(evcode%8)) != 0 {
							dev.Capabilities[evtype][evcode] = fmt.Sprintf("0x%x", evcode)

						}
					}

				}

			}

			if evtype == EV_ABS {

				var absbits []byte
				if absbits, err = IoctlInputBit(dev.fd, evtype, ABS_MAX); err == nil {

					for abscode := 0; abscode < ABS_MAX; abscode++ {
						if absbits[abscode/8]&(1<<uint(abscode%8)) != 0 {

							dev.Capabilities[evtype][abscode] = fmt.Sprintf("0x%x", abscode)

							//hat not have absinfo
							if abscode < ABS_HAT0X || abscode > ABS_HAT3Y {

								var absinfobits []byte

								if absinfobits, err = IoctlInputAbs(dev.fd, abscode); err == nil {
									var a AbsInfo

									a.Unpack(absinfobits[:])
									dev.Absinfos[abscode] = a

								}

							}

						}

					}

				}

			}

		}
	}

	dev.File = os.NewFile(uintptr(dev.fd), dev.Fn)
	if dev.rawconn, err = dev.File.SyscallConn(); err != nil {
		dev.File.Close()
		return nil, err
	}

	return &dev, nil
}

// control runs f on the fd, which the runtime keeps open meanwhile (no reuse by another file
// after a Close).
func (dev *Device) control(f func(fd int) error) error {
	if dev.rawconn == nil { // not opened with Open
		return f(dev.fd)
	}
	var ferr error
	if err := dev.rawconn.Control(func(fd uintptr) { ferr = f(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

func (dev *Device) Error() <-chan error {

	return dev.errorchan
}

// startReader registers a reader, false when the device is already closed.
func (dev *Device) startReader() bool {
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.closed {
		return false
	}
	dev.readers++
	return true
}

// stopReader: the last reader of a closed device signals readersDone.
func (dev *Device) stopReader() {
	dev.mu.Lock()
	defer dev.mu.Unlock()
	dev.readers--
	if dev.readers == 0 && dev.closed {
		close(dev.readersDone)
	}
}

// read reads a batch: in the netpoller with Open, a plain read otherwise.
func (dev *Device) read(data []byte) (int, error) {
	if dev.File == nil {
		return unix.Read(dev.fd, data)
	}
	return dev.File.Read(data)
}

// readLoop reads the events until the device is closed or fails: one read per batch.
func (dev *Device) readLoop(buffer func() []byte, send func(data []byte), release func()) {
	defer dev.stopReader()
	defer release()

	for {
		data := buffer()
		n, err := dev.read(data)

		if atomic.LoadInt32(&dev.stopped) == 1 {
			return
		}

		switch {
		case err == nil && n > 0:
			send(data[:n])
		case err == syscall.EINTR || err == syscall.EAGAIN:
		default:
			if err == nil {
				err = io.EOF
			}
			select {
			case dev.errorchan <- err:
			case <-time.After(time.Duration(100) * time.Millisecond):
			}
			return
		}
	}
}

func (dev *Device) UnsafeRead() chan []Event {
	if !dev.startReader() {
		return dev.unsafeeventchan
	}

	// a buffer of the pool is given with each batch and comes back with UnsafeReadDone
	events := eventPoolUnsafe.Get().(*[deviceinputeventsize * 64]byte)
	go dev.readLoop(
		func() []byte { return events[:] },
		func(data []byte) {
			select {
			case dev.unsafeeventchan <- UnsafeUnpackDeviceInputEvents(data):
				events = eventPoolUnsafe.Get().(*[deviceinputeventsize * 64]byte)
			case <-dev.stop:
			}
		},
		func() { eventPoolUnsafe.Put(events) },
	)
	return dev.unsafeeventchan
}

func (dev *Device) Read() chan []*Event {
	if !dev.startReader() {
		return dev.eventchan
	}

	var events [deviceinputeventsize * 64]byte
	go dev.readLoop(
		func() []byte { return events[:] },
		func(data []byte) {
			p := UnpackDeviceInputEvents(data)
			select {
			case dev.eventchan <- p:
			case <-dev.stop:
				dev.ReadDone(p)
			}
		},
		func() {},
	)
	return dev.eventchan
}

func (dev *Device) Grab(state bool) error {
	return dev.control(func(fd int) error { return IoctlInputGrab(fd, state) })
}

func (dev *Device) StopRead() {
	dev.Close()
}

func (dev *Device) ReadDone(events []*Event) {

	for _, ev := range events {
		eventPool.Put(ev)
	}
}

func (dev *Device) UnsafeReadDone(events []Event) {
	eventPoolUnsafe.Put((*[deviceinputeventsize * 64]byte)(unsafe.Pointer(&events[0])))
}

// Close stops the readers and closes the device. A read in progress is woken by the runtime, which
// closes the fd once no read uses it.
func (dev *Device) Close() error {
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.closed {
		return nil
	}
	dev.closed = true
	atomic.StoreInt32(&dev.stopped, 1)
	if dev.stop == nil { // not opened with Open
		return nil
	}
	close(dev.stop)

	if dev.readers == 0 {
		close(dev.readersDone)
	}
	if dev.File == nil {
		return syscall.Close(dev.fd)
	}
	return dev.File.Close()
}

func (dev *Device) KeysState() ([]byte, error) {

	var keybits []byte
	var err error

	if err = dev.control(func(fd int) (e error) { keybits, e = IoctlInputKey(fd); return }); err == nil {
		return keybits, nil
	}

	return nil, ErrEvBits

}

func (dev *Device) LesdsState() ([]byte, error) {

	var ledsbits []byte
	var err error

	if err = dev.control(func(fd int) (e error) { ledsbits, e = IoctlLeds(fd); return }); err == nil {
		return ledsbits, nil
	}

	return nil, ErrEvBits

}

func (dev *Device) AbsState(abscode int) (AbsInfo, error) {
	var a AbsInfo

	var absinfobits []byte
	var err error

	if err = dev.control(func(fd int) (e error) { absinfobits, e = IoctlInputAbs(fd, abscode); return }); err == nil {
		var a AbsInfo

		a.Unpack(absinfobits[:])
		dev.Absinfos[abscode] = a
		return a, nil
	}

	return a, ErrAbsBits

}
func (dev *Device) IoCtl(name uintptr, data unsafe.Pointer) error {
	return dev.control(func(fd int) error {
		if errno := ioctl(uintptr(fd), name, data); errno != 0 {
			return errno
		}
		return nil
	})
}

func (dev *Device) Write(data []byte) (int, error) {
	if dev.File == nil {
		return unix.Write(dev.fd, data)
	}
	return dev.File.Write(data)
}

func (dev *Device) Sync() error {
	return dev.control(syscall.Fsync)
}

func (dev *Device) GetScanCode(code uint16) (uint16, error) {
	var sc uint16
	err := dev.control(func(fd int) (e error) { sc, e = IoctlGetScanCode(fd, code); return })
	return sc, err
}
