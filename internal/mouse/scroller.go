package mouse

import "math"

// Touch is one finger contact as Magic Mouse 2 reports it
// (magicmouse_emit_touch() in Linux drivers/hid/hid-magicmouse.c).
type Touch struct {
	ID, X, Y, State, Size int
}

const (
	touchStateMask = 0xF0
	touchStateDrag = 0x40
)

// parseTouch decodes 8 bytes of a touch record.
func parseTouch(t []byte) Touch {
	x := int32(uint32(t[1])<<28|uint32(t[0])<<20) >> 20
	y := -(int32(uint32(t[2])<<24|uint32(t[1])<<16) >> 20)
	return Touch{
		ID:    int(t[6]<<2|t[5]>>6) & 0xF,
		X:     int(x),
		Y:     int(y),
		State: int(t[7]) & touchStateMask,
		Size:  int(t[5]) & 0x3F,
	}
}

// Palm and accidental-scroll filter. Touch coordinates are relative to the mouse
// surface: when the hand moves the mouse, a resting finger barely slides on it
// (recorded: 100-250 units for 1500-3600 of mouse travel), while a scrolling finger
// travels several times more than the mouse moves under its pressure. So the
// finger's path is compared with the mouse travel over the same short window.
//
// The zones, the ratio, the deadzone and the swipe distance can be changed in the
// settings (package config); the values here are their defaults.
const (
	windowS         = 0.1 // window over which finger path and mouse travel are compared
	fingerRatio     = 1.5 // a finger scrolls if its path exceeds mouse travel this many times
	fingerRatioZone = 0.5 // same at the edges of the wheel band, where the index finger may rest
	moveJitter      = 30  // mouse travel per window below this is pressure jitter, not movement
	deadzone        = 45  // finger path (~1 mm) before a touch becomes a scroll

	fingerMinSize = 4   // smaller contacts are a palm edge or a finger at the rim, not a gesture
	scrollZone    = 400 // |x| of the "wheel" band: recorded scrolling is almost all in -300..+100
	freeZone      = 300 // |x| of the band's middle: mouse movement does not hold scrolling back at all
	swipeStart    = 25  // second finger's path after which it is a two-finger gesture
	swipeDist     = 350 // mean path of two fingers that fires a swipe
	swipeJoinS    = 0.5 // a scroll this young that a second finger joins becomes a swipe
	maxStep       = 400 // one report's finger move beyond this is a different finger (~9 mm in ~11 ms)

	inertiaSampleS  = 0.06 // release speed from the last 60 ms of the gesture
	inertiaMinSpeed = 2500 // wheel units (120 = one notch) per second; slow gestures don't coast
	inertiaMaxSpeed = 30000
	inertiaStop     = 150
	inertiaTickS    = 0.016
)

type sample struct {
	t float64
	v float64
}

type point struct{ x, y int }

// Scroller turns finger movement into wheel units (120 = one notch).
//
// One finger leads the scroll: the first to move further than deadzone from its
// start while clearly outrunning the mouse itself. Two fingers moving together are a
// swipe: Swipe(direction) fires once per gesture.
type Scroller struct {
	Speed   float64
	Sign    float64
	Zone    int // only a finger with |x| < Zone starts scrolling; 0 = anywhere
	MaxSize int

	// Tuning (settings): see the defaults above.
	Free      int     // |x| of the band's middle where mouse movement never holds scrolling back
	Ratio     float64 // how many times a finger must outrun the mouse outside the band
	Dead      int     // finger path before a touch becomes a scroll
	SwipeDist int     // two-finger path that fires a swipe

	Emit         func(axis byte, amount float64)
	StartInertia func(velocity float64, axis byte)
	StopInertia  func()
	Swipe        func(direction string)

	start      map[int]point // gesture origins (swipes: whole surface)
	zoneStart  map[int]point // scroll origins (inside the band)
	cameIn     map[int]bool  // fingers that slid into the band from the side
	prev       map[int]point
	fingerPath map[int][]sample
	mousePath  []sample
	Active     int // -1: none
	last       point
	Axis       byte // 'v' or 'h'
	recent     []sample
	swipeDone  bool
	swipeIDs   [2]int  // the two fingers of the last swipe: it is over once both are gone
	swiping    bool    // a two-finger gesture until the fingers lift: no scrolling
	activeAt   float64 // when the scroll began
}

func NewScroller() *Scroller {
	s := &Scroller{Speed: 1, Sign: 1, Active: -1, Axis: 'v',
		Free: freeZone, Ratio: fingerRatio, Dead: deadzone, SwipeDist: swipeDist,
		Emit: func(byte, float64) {}, StartInertia: func(float64, byte) {}, StopInertia: func() {}}
	s.clear()
	return s
}

func (s *Scroller) clear() {
	s.start = map[int]point{}
	s.zoneStart = map[int]point{}
	s.cameIn = map[int]bool{}
	s.prev = map[int]point{}
	s.fingerPath = map[int][]sample{}
}

// Reset: fingers lifted or a click — the gesture is over, no coasting.
func (s *Scroller) Reset() {
	s.clear()
	s.swipeDone = false
	s.swiping = false
	s.endGesture()
}

func (s *Scroller) endGesture() {
	s.StopInertia()
	s.Active = -1
	s.recent = s.recent[:0]
}

// release: the finger left mid-scroll — the page coasts on.
func (s *Scroller) release(now float64) {
	axis := s.Axis
	samples := append([]sample(nil), s.recent...)
	s.endGesture()
	// The finger stopped and then lifted: not a flick.
	if len(samples) < 2 || now-samples[len(samples)-1].t > inertiaSampleS*2 {
		return
	}
	last := samples[len(samples)-1].t
	var recent []sample
	for _, x := range samples {
		if last-x.t <= inertiaSampleS {
			recent = append(recent, x)
		}
	}
	if len(recent) < 2 {
		return
	}
	span := math.Max(last-recent[0].t, 1.0/90)
	sum := 0.0
	for _, x := range recent {
		sum += x.v
	}
	v := sum / span
	if math.Abs(v) < inertiaMinSpeed {
		return
	}
	s.StartInertia(math.Max(-inertiaMaxSpeed, math.Min(inertiaMaxSpeed, v)), axis)
}

func windowed(path []sample, now float64) []sample {
	i := 0
	for i < len(path) && now-path[i].t > windowS {
		i++
	}
	return path[i:]
}

func total(path []sample) float64 {
	sum := 0.0
	for _, x := range path {
		sum += x.v
	}
	return sum
}

// ratio: how much a finger must outrun the mouse. In the wheel band there is no
// palm, so a finger scrolling on the move only needs to stand out from drift.
func (s *Scroller) ratio(id int) float64 {
	if s.Zone > 0 {
		p, ok := s.prev[id]
		x := s.Zone
		if ok {
			x = abs(p.x)
		}
		if x < s.Free {
			return 0 // middle of the band: like a real wheel, it turns while the mouse moves
		}
		if x < s.Zone {
			return math.Min(fingerRatioZone, s.Ratio)
		}
	}
	return s.Ratio
}

func (s *Scroller) leads(id int, mouse float64) bool {
	return mouse < moveJitter || total(s.fingerPath[id]) > mouse*s.ratio(id)
}

// Feed processes one report: touches and mouse movement.
func (s *Scroller) Feed(touches []Touch, now float64, dx, dy int) {
	current := map[int]Touch{}
	for _, t := range touches {
		current[t.ID] = t
	}
	for id := range s.start {
		if _, ok := current[id]; !ok {
			delete(s.start, id)
			delete(s.zoneStart, id)
			delete(s.cameIn, id)
			delete(s.prev, id)
			delete(s.fingerPath, id)
		}
	}
	// A new touch stops coasting, like a finger holding the page.
	for _, t := range touches {
		if _, ok := s.start[t.ID]; !ok {
			s.StopInertia()
			break
		}
	}
	if s.Active >= 0 {
		if _, ok := current[s.Active]; !ok {
			s.release(now)
		}
	}

	s.mousePath = append(windowed(s.mousePath, now), sample{now, float64(abs(dx) + abs(dy))})
	mouse := total(s.mousePath)
	if mouse >= moveJitter {
		s.StopInertia() // the mouse is being moved: a coasting page stops
	}
	if len(current) == 0 {
		s.start = map[int]point{}
		s.swipeDone = false
		s.swiping = false
		return
	}
	if s.swipeDone { // a third finger or a rim contact left on the shell doesn't hold it
		gone := true
		for _, t := range touches {
			if t.ID == s.swipeIDs[0] || t.ID == s.swipeIDs[1] {
				gone = false
			}
		}
		s.swipeDone = !gone
	}
	for _, t := range touches {
		p, ok := s.prev[t.ID]
		if !ok {
			p = point{t.X, t.Y}
		}
		s.prev[t.ID] = point{t.X, t.Y}
		s.fingerPath[t.ID] = append(windowed(s.fingerPath[t.ID], now), sample{now, float64(max(abs(t.X-p.x), abs(t.Y-p.y)))})
		// While the finger rides along with the hand, its origin rides too.
		if _, ok := s.start[t.ID]; !ok || !s.leads(t.ID, mouse) {
			s.start[t.ID] = point{t.X, t.Y}
		}
		// Scroll origin: outside the band a finger accumulates nothing; once it slides
		// in, counting starts from the entry point.
		outside := s.Zone > 0 && abs(t.X) >= s.Zone
		if outside && t.ID != s.Active {
			s.cameIn[t.ID] = true
		}
		if _, ok := s.zoneStart[t.ID]; !ok || outside || !s.leads(t.ID, mouse) {
			s.zoneStart[t.ID] = point{t.X, t.Y}
		}
	}

	if s.Active >= 0 && now-s.activeAt < swipeJoinS && s.joined(touches, mouse) {
		// A second finger moves along with the one that has just started scrolling: a
		// swipe whose second finger only now outran the mouse the hand nudged.
		s.endGesture()
		s.swiping = true
	}
	if s.Active < 0 {
		if s.swipeDone || s.twoFingers(touches, mouse) || s.swiping {
			return
		}
		s.pickFinger(touches, mouse)
		if s.Active >= 0 {
			s.activeAt = now
		}
		return
	}
	if mouse >= 2*moveJitter && total(s.fingerPath[s.Active]) < mouse*math.Min(1, s.ratio(s.Active)) {
		// The hand moved the mouse, the finger just rests: the gesture ends without
		// coasting. Softer than the start condition: a finger slowing to reverse keeps it.
		s.endGesture()
		return
	}
	t := current[s.Active]
	dxf, dyf := t.X-s.last.x, t.Y-s.last.y
	s.last = point{t.X, t.Y}
	if t.State == touchStateDrag {
		d := dyf
		if s.Axis == 'h' {
			d = dxf
		}
		if abs(d) > maxStep { // a new finger took the lifted one's ID: not a move
			s.endGesture()
			return
		}
		// Gentle acceleration: a fast gesture scrolls further.
		amount := float64(d) * s.Speed * (1 + math.Abs(float64(d))/40) * s.Sign
		s.recent = append(s.recent, sample{now, amount})
		if len(s.recent) > 32 {
			s.recent = s.recent[len(s.recent)-32:]
		}
		if amount != 0 {
			s.Emit(s.Axis, amount)
		}
	}
}

// fingers: the touches that move on their own (not riding along with the hand); in a
// swipe, every finger.
func (s *Scroller) fingers(touches []Touch, mouse float64) []Touch {
	var out []Touch
	for _, t := range touches {
		if t.State == touchStateDrag && t.Size >= fingerMinSize &&
			!(s.MaxSize > 0 && t.Size > s.MaxSize) && (s.swiping || s.leads(t.ID, mouse)) {
			out = append(out, t)
		}
	}
	return out
}

// joined: another finger has moved, on its own, the same way as the scrolling one.
func (s *Scroller) joined(touches []Touch, mouse float64) bool {
	var a point
	found := false
	for _, t := range touches {
		if t.ID == s.Active {
			o := s.start[t.ID]
			a, found = point{t.X - o.x, t.Y - o.y}, true
		}
	}
	if !found || max(abs(a.x), abs(a.y)) < swipeStart {
		return false
	}
	for _, t := range s.fingers(touches, mouse) {
		if t.ID == s.Active {
			continue
		}
		o := s.start[t.ID]
		b := point{t.X - o.x, t.Y - o.y}
		if max(abs(b.x), abs(b.y)) >= swipeStart && a.x*b.x+a.y*b.y > 0 {
			return true
		}
	}
	return false
}

// twoFingers: two fingers moving together — a swipe. true: don't start scrolling.
func (s *Scroller) twoFingers(touches []Touch, mouse float64) bool {
	var moves []point
	var ids []int
	for _, t := range s.fingers(touches, mouse) {
		o := s.start[t.ID]
		moves = append(moves, point{t.X - o.x, t.Y - o.y})
		ids = append(ids, t.ID)
	}
	if len(moves) < 2 {
		return false
	}
	mag := func(p point) int { return max(abs(p.x), abs(p.y)) }
	for i := range moves { // two largest first
		for j := i + 1; j < len(moves); j++ {
			if mag(moves[j]) > mag(moves[i]) {
				moves[i], moves[j] = moves[j], moves[i]
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	a, b := moves[0], moves[1]
	s.swipeIDs = [2]int{ids[0], ids[1]}
	if mag(b) < swipeStart {
		return false // the second finger rests: the first may scroll
	}
	ax, ay := float64(a.x+b.x)/2, float64(a.y+b.y)/2
	var together bool
	var dist float64
	var dir string
	if math.Abs(ax) >= math.Abs(ay) {
		together, dist = a.x*b.x > 0, math.Abs(ax)
		dir = "left"
		if ax > 0 {
			dir = "right"
		}
	} else {
		together, dist = a.y*b.y > 0, math.Abs(ay)
		dir = "up" // towards the front of the mouse (y < 0), away from the hand
		if ay > 0 {
			dir = "down"
		}
	}
	if together && dist >= float64(s.SwipeDist) {
		s.swipeDone = true
		if s.Swipe != nil {
			s.Swipe(dir)
		}
	}
	return true
}

func (s *Scroller) pickFinger(touches []Touch, mouse float64) {
	var best *Touch
	bestDist := s.Dead
	for i := range touches {
		t := &touches[i]
		if t.State != touchStateDrag || (s.MaxSize > 0 && t.Size > s.MaxSize) || !s.leads(t.ID, mouse) {
			continue
		}
		if s.Zone > 0 && abs(t.X) >= s.Zone {
			continue // outside the wheel band: the finger rests or moves, it doesn't scroll
		}
		o := s.zoneStart[t.ID]
		// A finger that slid in from the side scrolls only vertically: the slide itself
		// is not a horizontal scroll.
		dist := max(abs(t.X-o.x), abs(t.Y-o.y))
		if s.cameIn[t.ID] {
			dist = abs(t.Y - o.y)
		}
		if dist >= bestDist {
			best, bestDist = t, dist
		}
	}
	if best == nil {
		return
	}
	o := s.zoneStart[best.ID]
	s.Active = best.ID
	s.last = point{best.X, best.Y}
	s.Axis = 'v'
	if !s.cameIn[best.ID] && float64(abs(best.X-o.x)) > float64(abs(best.Y-o.y))*1.5 {
		s.Axis = 'h'
	}
	// The path up to the deadzone scrolls too: the start of the gesture isn't lost.
	d := best.Y - o.y
	if s.Axis == 'h' {
		d = best.X - o.x
	}
	s.Emit(s.Axis, float64(d)*s.Speed*s.Sign)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
