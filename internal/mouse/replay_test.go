package mouse

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PetukhovAlexey/openmagic/internal/config"
)

var update = flag.Bool("update", false, "rewrite the replay summaries in testdata")

// eventLog is a sensor window that keeps the events.
type eventLog struct{ events []string }

func (m *eventLog) Active() bool { return true }
func (m *eventLog) Publish(line string) {
	if strings.HasPrefix(line, "E ") {
		m.events = append(m.events, line[2:])
	}
}

// summary is what a recorded session did, as Windows saw it.
type summary struct {
	Reports      int            `json:"reports"`       // touch reports from the mouse
	Presses      map[string]int `json:"presses"`       // button presses Windows got
	Events       map[string]int `json:"events"`        // middle clicks and swipes
	WheelDown    int            `json:"wheel_down"`    // wheel steps (inertia off)
	WheelUp      int            `json:"wheel_up"`      //
	PanLeft      int            `json:"pan_left"`      //
	PanRight     int            `json:"pan_right"`     //
	Requests     int            `json:"requests"`      // Windows' requests on the control channel
	Replies      int            `json:"replies"`       // the mouse's replies Windows got
	Swallowed    int            `json:"swallowed"`     // the mouse's replies to our own commands
	TouchEnables int            `json:"touch_enables"` // our touch enable commands
}

// replay runs a recording through a fresh filter. Time is the recording's; timers the
// filter would start (touch enable, coasting) are replaced by what the recording says
// happened, so the result does not depend on the machine's speed.
func replay(t *testing.T, r io.Reader) summary {
	t.Helper()
	t.Setenv("ProgramData", t.TempDir())
	saved := enableDelays
	enableDelays = nil
	defer func() { enableDelays = saved }()
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	f := NewFilter()
	f.settings = config.File{Default: config.Defaults()}
	f.IsMouse = func(a [6]byte) bool {
		return a[0]&0xF0 == 0x50 && bytes.Equal(a[1:], []byte{0x44, 0x33, 0x22, 0x11, 0x00})
	}
	mon := &eventLog{}
	f.Monitor = mon
	s := &fakeSession{}
	f.Attach(s)
	defer f.Close()
	defer f.Detach()

	sum := summary{Presses: map[string]int{}, Events: map[string]int{}}
	buttons := map[uint16]byte{}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for line := 1; sc.Scan(); line++ {
		fields := strings.SplitN(sc.Text(), " ", 3)
		if len(fields) != 3 || len(fields[1]) != 1 {
			t.Fatalf("line %d: %q", line, sc.Text())
		}
		at, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		f.mu.Lock()
		f.epoch = time.Now().Add(-time.Duration(at * float64(time.Second)))
		f.mu.Unlock()
		kind, arg := fields[1][0], fields[2]
		switch kind {
		case 'T', 'S':
			handle, rest, _ := strings.Cut(arg, " ") // S: the settings follow
			h, err := strconv.ParseUint(strings.TrimPrefix(handle, "0x"), 16, 16)
			if err != nil {
				t.Fatalf("line %d: handle %q", line, handle)
			}
			f.mu.Lock()
			l := f.links[uint16(h)]
			f.mu.Unlock()
			if l == nil {
				continue
			}
			if kind == 'T' {
				sum.TouchEnables++
				f.enableTouch(l, 10)
				continue
			}
			st := config.Defaults()
			if err := json.Unmarshal([]byte(rest), &st); err != nil {
				t.Fatalf("line %d: %v", line, err)
			}
			st.Inertia = false // coasting runs on a real-time timer
			f.mu.Lock()
			f.settings.Set(FormatAddr(l.addr), st)
			f.applyTo(l)
			f.mu.Unlock()
			continue
		}
		p, err := hex.DecodeString(arg)
		if err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		switch kind {
		case 'E':
			f.OnEvent(p)
		case 'C':
			f.OnCommand(p)
		case 'O':
			h, cid, payload, ok := parseACL(p)
			f.mu.Lock()
			l := f.links[h]
			isCtrl := ok && l != nil && cid == l.mouseCID[psmControl] && len(payload) > 0 && hidpRequests[payload[0]>>4]
			f.mu.Unlock()
			if isCtrl {
				sum.Requests++
			}
			f.OnACLOut(p)
		case 'I':
			h, cid, payload, ok := parseACL(p)
			f.mu.Lock()
			l := f.links[h]
			var hc, hi uint16
			if l != nil {
				hc, hi = l.hostCID[psmControl], l.hostCID[psmInterrupt]
			}
			f.mu.Unlock()
			out := f.OnACLIn(p)
			switch {
			case !ok || l == nil:
			case cid == hc && len(payload) > 0 && (payload[0]>>4 == hidpHandshake || payload[0]>>4 == hidpData):
				if out == nil {
					sum.Swallowed++
				} else {
					sum.Replies++
				}
			case cid == hi && len(payload) > 1 && payload[0] == 0xA1 && payload[1] == reportMouse:
				sum.Reports++
				if _, _, rep, ok := parseACL(out); ok && len(rep) == 9 {
					b, wheel, pan := rep[2], int8(rep[7]), int8(rep[8])
					for bit, name := range map[byte]string{btnLeft: "left", btnRight: "right", btnMiddle: "middle"} {
						if b&bit != 0 && buttons[h]&bit == 0 {
							sum.Presses[name]++
						}
					}
					buttons[h] = b
					if wheel < 0 {
						sum.WheelDown -= int(wheel)
					} else {
						sum.WheelUp += int(wheel)
					}
					if pan < 0 {
						sum.PanLeft -= int(pan)
					} else {
						sum.PanRight += int(pan)
					}
				}
			}
		default:
			t.Fatalf("line %d: kind %c", line, kind)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	for _, e := range mon.events {
		sum.Events[e]++
	}
	// Presses by pressButton/pressKeys (swipes) come as injected reports.
	for _, p := range s.in {
		if _, _, rep, ok := parseACL(p); ok && len(rep) >= 4 && rep[0] == 0xA1 && rep[1] == reportMouse {
			for bit, name := range map[byte]string{btnBack: "back", btnForward: "forward"} {
				if rep[2]&bit != 0 {
					sum.Presses[name]++
				}
			}
		} else if ok && len(rep) >= 4 && rep[0] == 0xA1 && rep[1] == reportKeyboard && rep[3] != 0 {
			sum.Presses[fmt.Sprintf("key %#x+%#x", rep[2], rep[3])]++
		}
	}
	f.mu.Unlock()
	return sum
}

// TestReplay replays the recorded sessions in testdata against their summaries.
func TestReplay(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("testdata", "*.rec.gz"))
	if len(files) == 0 {
		t.Skip("no recordings in testdata")
	}
	for _, path := range files {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := replay(t, bytes.NewReader(data))
			golden := strings.TrimSuffix(path, ".rec.gz") + ".json"
			js, _ := json.MarshalIndent(got, "", "  ")
			if *update {
				if err := os.WriteFile(golden, append(js, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")) // a Windows checkout may turn LF into CRLF
			if strings.TrimSpace(string(want)) != string(js) {
				t.Fatalf("the session plays differently now:\ngot  %s\nwant %s", js, want)
			}
		})
	}
}

// A session recorded from the filter replays to the same reports, and the recording
// keeps neither the mouse's address nor link keys.
func TestRecordRoundTrip(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	saved := enableDelays
	enableDelays = nil
	defer func() { enableDelays = saved }()
	f := NewFilter()
	f.settings = config.File{Default: config.Defaults()}
	f.settings.Default.Inertia = false
	f.IsMouse = func(a [6]byte) bool { return a == mouseAddr }
	mon := &eventLog{}
	f.Monitor = mon
	f.Attach(&fakeSession{})
	defer f.Close()
	var buf bytes.Buffer
	f.Record(nopCloser{&buf})

	key := bytes.Repeat([]byte{0xAB}, 16)
	f.OnEvent(append([]byte{0x17, 6}, mouseAddr[:]...))
	f.OnCommand(append(append([]byte{0x0B, 0x04, 22}, mouseAddr[:]...), key...))
	ev := append([]byte{0x03, 11, 0, 0x0b, 0}, mouseAddr[:]...)
	f.OnEvent(append(ev, 1, 0))
	f.OnACLIn(acl(0x0b, 1, signal(2, 5, psmControl, 0x41)))
	f.OnACLOut(acl(0x0b, 1, signal(3, 5, 0x40, 0x41, 0, 0)))
	f.OnACLIn(acl(0x0b, 1, signal(2, 6, psmInterrupt, 0x42)))
	f.OnACLOut(acl(0x0b, 1, signal(3, 6, 0x43, 0x42, 0, 0)))
	f.mu.Lock()
	l := f.links[0x0b]
	f.mu.Unlock()
	f.enableTouch(l, 10)
	f.OnACLIn(acl(0x0b, 0x40, []byte{hidpHandshake << 4})) // the reply to our enable
	f.OnACLOut(acl(0x0b, 0x41, []byte{hidpGetReport<<4 | 1, 0x90}))
	f.OnACLIn(acl(0x0b, 0x40, []byte{hidpData<<4 | 1, 0x90, 0x47}))
	var direct []string
	press := func(buttons byte, x int) {
		r := append([]byte{0x12, buttons, 0, 0, 0, 0}, make([]byte, 8)...)
		r = append(r, encodeTouch(1, x, -600, 12, 0x40)...)
		out := f.OnACLIn(acl(0x0b, 0x43, append([]byte{0xA1}, r...)))
		direct = append(direct, hex.EncodeToString(out))
		f.mu.Lock()
		f.epoch = f.epoch.Add(-20 * time.Millisecond)
		f.mu.Unlock()
	}
	for range 15 {
		press(0, 0)
	}
	press(1, 0)
	press(0, 0)
	f.OnEvent([]byte{0x05, 4, 0, 0x0b, 0, 0x13})
	if err := f.StopRecording(); err != nil {
		t.Fatal(err)
	}
	f.Detach()

	gz, _ := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	text, _ := io.ReadAll(gz)
	if bytes.Contains(text, []byte(hex.EncodeToString(mouseAddr[:]))) || bytes.Contains(text, []byte(hex.EncodeToString(key))) {
		t.Fatalf("the recording keeps the address or the key:\n%s", text)
	}
	got := replay(t, bytes.NewReader(buf.Bytes()))
	if got.Reports != 17 || got.Presses["middle"] != 1 || got.Events["middle"] != 1 ||
		got.Requests != 1 || got.Replies != 1 || got.Swallowed != 1 || got.TouchEnables != 1 {
		t.Fatalf("replay: %+v\n%s", got, text)
	}
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
