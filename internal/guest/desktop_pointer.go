//go:build linux

package guest

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"image/png"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

const (
	pointerStays = 15 * time.Second // agents think for seconds between actions
	pointerCheck = 500 * time.Millisecond
)

// Made with: rsvg-convert pointer.svg -o pointer.png
//
//go:embed pointer.png
var pointerPNG []byte

var viewers atomic.Int64

// showPointer shows people who watch the desktop an agent's pointer while agents act,
// and not once a person does.
func showPointer(dir, socket string, stays time.Duration) {
	var w *pointerWindow
	var past time.Duration // the action a person took over after
	for {
		if mark, err := os.Open(filepath.Join(dir, markFile)); err == nil {
			d := &desktopMCP{mark: mark}
			now, acted := monotonic(), d.read(actedAt)
			show := viewers.Load() > 0 && acted != past && (now-acted < stays || d.othersAct())
			if show && w == nil {
				if w, err = openPointer(socket); err != nil {
					log.Printf("the agent's pointer: %v", err)
				}
			}
			if show && w != nil {
				if idle, err := w.idle(); err != nil {
					log.Printf("the agent's pointer: %v", err)
					show = false
				} else if d.byPerson(now, idle) {
					show, past = false, acted
				}
			}
			if !show && w != nil {
				w.Close()
				w = nil
			}
			mark.Close()
		}
		if w == nil {
			time.Sleep(pointerCheck)
			continue
		}
		raise := true // above what has opened since
		for start := time.Now(); w != nil && time.Since(start) < pointerCheck; time.Sleep(time.Second / 20) {
			if w.follow(raise) != nil {
				w.Close()
				w = nil
			}
			raise = false
		}
	}
}

// pointerWindow is a window that looks like a pointer and lets all input through. It's
// gone once its connection to X is closed.
type pointerWindow struct {
	net.Conn
	r         *bufio.Reader
	root, win uint32
	saver     byte // the opcode of the extension that knows the idle time
	shown     bool
	x, y      int32
}

var le = binary.LittleEndian

func openPointer(socket string) (_ *pointerWindow, err error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()
	w := &pointerWindow{Conn: conn, r: bufio.NewReader(conn)}
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte{'l', 0, 11, 0, 0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		return nil, err
	}
	head := make([]byte, 8)
	if _, err := io.ReadFull(w.r, head); err != nil {
		return nil, err
	}
	setup := make([]byte, 4*int(le.Uint16(head[6:])))
	if _, err := io.ReadFull(w.r, setup); err != nil {
		return nil, err
	}
	if head[0] != 1 {
		return nil, errors.New("the X server refuses the connection")
	}
	id := le.Uint32(setup[4:])
	vendor, formats := int(le.Uint16(setup[16:])), int(setup[21])
	screen := setup[32+(vendor+3)&^3+8*formats:]
	w.root, w.win = le.Uint32(screen), id
	var visual uint32 // with transparency
	for d := screen[40:]; len(d) >= 8 && visual == 0; d = d[8+24*int(le.Uint16(d[2:])):] {
		if d[0] == 32 && le.Uint16(d[2:]) > 0 {
			visual = le.Uint32(d[8:])
		}
	}
	img, err := png.Decode(bytes.NewReader(pointerPNG))
	if err != nil {
		return nil, err
	}
	size := [2]uint16{uint16(img.Bounds().Dx()), uint16(img.Bounds().Dy())}
	var pixels []byte
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
			pixels = append(pixels, c.B, c.G, c.R, c.A)
		}
	}
	colormap, pixmap, gc := id+1, id+2, id+3
	var named [6][]byte
	for i, n := range []struct {
		op   byte // QueryExtension or InternAtom
		name string
	}{{98, "SHAPE"}, {98, "MIT-SCREEN-SAVER"}, {16, "_NET_WM_WINDOW_TYPE"}, {16, "_NET_WM_WINDOW_TYPE_DND"},
		{16, "_NET_WM_NAME"}, {16, "_NET_WM_PID"}} {
		w.request(n.op, 0, uint16(len(n.name)), uint16(0), []byte(n.name))
		if named[i], err = w.reply(); err != nil {
			return nil, err
		}
	}
	shape := named[0][9]
	w.saver = named[1][9]
	w.request(78, 0, colormap, w.root, visual)                                 // CreateColormap
	w.request(53, 32, pixmap, w.root, size)                                    // CreatePixmap
	w.request(55, 0, gc, pixmap, uint32(0))                                    // CreateGC
	w.request(72, 2, pixmap, gc, size, uint32(0), []byte{0, 32, 0, 0}, pixels) // PutImage
	// CreateWindow, with its background, border, override-redirect and colormap
	w.request(1, 32, w.win, w.root, uint32(0), size, uint16(0), uint16(1), visual,
		uint32(1<<0|1<<3|1<<9|1<<13), pixmap, uint32(0), uint32(1), colormap)
	w.request(shape, 1, []byte{0, 2, 0, 0}, w.win, uint32(0)) // ShapeRectangles: none takes input
	// ChangeProperty. As a drag's icon, CUA's driver doesn't take it for a menu that holds
	// the keyboard; without a name and an owner, it looks for them at each of its steps.
	w.request(18, 0, w.win, named[2][8:12], uint32(4), []byte{32, 0, 0, 0}, uint32(1), named[3][8:12])
	w.request(18, 0, w.win, named[4][8:12], uint32(31), []byte{8, 0, 0, 0}, uint32(5), []byte("Agent"))
	w.request(18, 0, w.win, named[5][8:12], uint32(6), []byte{32, 0, 0, 0}, uint32(1), uint32(os.Getpid()))
	return w, nil
}

func (w *pointerWindow) idle() (time.Duration, error) {
	w.request(w.saver, 1, w.root) // QueryInfo
	r, err := w.reply()
	if err != nil {
		return 0, err
	}
	// Rounded up, or an agent's input could seem to have come just after its end.
	return time.Duration(le.Uint32(r[16:])+1) * time.Millisecond, nil
}

// follow moves the window most of the way to the desktop's pointer, so that it glides
// there in about 0.2 s. At first it goes straight there.
func (w *pointerWindow) follow(raise bool) error {
	w.request(38, 0, w.root) // QueryPointer
	r, err := w.reply()
	if err != nil {
		return err
	}
	dx, dy := int32(int16(le.Uint16(r[16:])))-w.x, int32(int16(le.Uint16(r[18:])))-w.y
	if w.shown {
		dx, dy = dx-dx*2/5, dy-dy*2/5
	}
	if dx == 0 && dy == 0 && !raise {
		return nil
	}
	w.x, w.y = w.x+dx, w.y+dy
	w.request(12, 0, w.win, uint32(1<<0|1<<1|1<<6), w.x-2, w.y-2, uint32(0)) // ConfigureWindow: x, y, on top
	if !w.shown {
		w.request(8, 0, w.win) // MapWindow
		w.shown = true
	}
	return nil
}

// request sends one of X's requests. What goes wrong with it is the next reply's error.
func (w *pointerWindow) request(op, data byte, fields ...any) {
	b := bytes.NewBuffer([]byte{op, data, 0, 0})
	for _, f := range fields {
		_ = binary.Write(b, le, f)
	}
	b.Write(make([]byte, -b.Len()&3))
	le.PutUint16(b.Bytes()[2:], uint16(b.Len()/4))
	_ = w.SetDeadline(time.Now().Add(time.Second))
	_, _ = w.Write(b.Bytes())
}

func (w *pointerWindow) reply() ([]byte, error) {
	for {
		b := make([]byte, 32)
		if _, err := io.ReadFull(w.r, b); err != nil {
			return nil, err
		}
		switch b[0] {
		case 0:
			return nil, fmt.Errorf("the X server refuses request %d with error %d", b[10], b[1])
		case 1:
			return b, nil
		} // else an event, which X sends unasked when the keyboard's layout changes
	}
}
