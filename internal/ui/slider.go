package ui

import (
	"image/color"
	"math"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// accentSlider is a drop-in replacement for widget.Slider tuned to the app's
// visual language: a dark inset groove with rounded ends, an accent-blue fill
// up to the knob, and a white knob that grows a soft halo on hover and a ring
// on keyboard focus. The input semantics — step snapping, tap-to-set, drag,
// arrow keys, the OnChanged/OnChangeEnded timing and SetValue behaviour —
// mirror Fyne's slider, so existing wiring keeps working unchanged.
type accentSlider struct {
	widget.BaseWidget

	Value float64
	Min   float64
	Max   float64
	Step  float64

	OnChanged     func(float64)
	OnChangeEnded func(float64)

	hovered       bool
	focused       bool
	disabled      bool
	pendingChange bool
}

const (
	sliderTrackH    = 6        // groove and fill thickness
	sliderThumbD    = 16       // knob diameter
	sliderEndPad    = 12       // horizontal padding so the knob never clips
	sliderHaloD     = 26       // hover halo diameter
	sliderRingD     = 22       // focus ring diameter
	sliderMinW      = 120      // minimum comfortable width
	sliderTrackIn   = 0x16181D // darker than panelFill — reads as a groove
	sliderTrackEdge = 0x343841 // same tone as the theme's input border
)

func newAccentSlider(min, max float64) *accentSlider {
	s := &accentSlider{Min: min, Max: max, Step: 1}
	s.Value = min
	s.ExtendBaseWidget(s)
	return s
}

var (
	_ fyne.Draggable    = (*accentSlider)(nil)
	_ fyne.Focusable    = (*accentSlider)(nil)
	_ desktop.Hoverable = (*accentSlider)(nil)
	_ fyne.Tappable     = (*accentSlider)(nil)
)

// Tapped jumps the value to the tapped position and takes focus so the arrow
// keys work straight afterwards.
func (s *accentSlider) Tapped(e *fyne.PointEvent) {
	if s.disabled {
		return
	}
	if !s.focused && !fyne.CurrentDevice().IsMobile() {
		if c := fyne.CurrentApp().Driver().CanvasForObject(s); c != nil {
			c.Focus(s)
		}
	}
	ratio := s.getRatio(e)
	last := s.Value
	s.updateValue(ratio)
	s.positionChanged(last, s.Value)
	s.fireChangeEnded()
}

func (s *accentSlider) Dragged(e *fyne.DragEvent) {
	if s.disabled {
		return
	}
	ratio := s.getRatio(&e.PointEvent)
	last := s.Value
	s.updateValue(ratio)
	s.positionChanged(last, s.Value)
}

func (s *accentSlider) DragEnd() {
	if !s.disabled {
		s.fireChangeEnded()
	}
}

func (s *accentSlider) TypedKey(key *fyne.KeyEvent) {
	if s.disabled {
		return
	}
	switch key.Name {
	case fyne.KeyLeft:
		s.SetValue(s.Value - s.Step)
	case fyne.KeyRight:
		s.SetValue(s.Value + s.Step)
	}
}

func (s *accentSlider) TypedRune(_ rune) {}

func (s *accentSlider) FocusGained() {
	s.focused = true
	if !s.disabled {
		s.Refresh()
	}
}

func (s *accentSlider) FocusLost() {
	s.focused = false
	if !s.disabled {
		s.Refresh()
	}
}

func (s *accentSlider) MouseIn(_ *desktop.MouseEvent) {
	s.hovered = true
	if !s.disabled {
		s.Refresh()
	}
}

func (s *accentSlider) MouseMoved(_ *desktop.MouseEvent) {}

func (s *accentSlider) MouseOut() {
	s.hovered = false
	if !s.disabled {
		s.Refresh()
	}
}

func (s *accentSlider) Disable() {
	if !s.disabled {
		defer s.Refresh()
	}
	s.disabled = true
}

func (s *accentSlider) Enable() {
	if s.disabled {
		defer s.Refresh()
	}
	s.disabled = false
}

func (s *accentSlider) Disabled() bool { return s.disabled }

func (s *accentSlider) SetValue(value float64) {
	if s.Value == value {
		return
	}
	last := s.Value
	s.Value = value
	s.clampValueToRange()
	s.positionChanged(last, s.Value)
	s.fireChangeEnded()
}

func (s *accentSlider) MinSize() fyne.Size {
	return fyne.NewSize(sliderMinW, sliderThumbD+14)
}

// ---------------------------------------------------------------------------
// Value plumbing — mirrors Fyne's slider so callbacks fire at the same times.
// ---------------------------------------------------------------------------

func (s *accentSlider) positionChanged(last, cur float64) {
	if s.almostEqual(last, cur) {
		return
	}
	s.Refresh()
	s.pendingChange = true
	if s.OnChanged != nil {
		s.OnChanged(s.Value)
	}
}

func (s *accentSlider) fireChangeEnded() {
	if !s.pendingChange {
		return
	}
	s.pendingChange = false
	if s.OnChangeEnded != nil {
		s.OnChangeEnded(s.Value)
	}
}

func (s *accentSlider) updateValue(ratio float64) {
	s.Value = s.Min + ratio*(s.Max-s.Min)
	s.clampValueToRange()
}

func (s *accentSlider) almostEqual(a, b float64) bool {
	return math.Abs(a-b) <= s.Step/2
}

func (s *accentSlider) clampValueToRange() {
	if s.Value >= s.Max {
		s.Value = s.Max
		return
	}
	if s.Value <= s.Min {
		s.Value = s.Min
		return
	}
	if s.Step == 0 { // extended sliders may not set this — leave the value alone
		return
	}
	value := s.Value
	step := s.Step
	invert := false
	if s.Value < 0 {
		invert = true
		value = -value
	}
	rem := math.Mod(value, step)
	if rem == 0 {
		return
	}
	min := value - rem
	if rem > step/2 {
		min += s.Step
	}
	if invert {
		s.Value = -min
	} else {
		s.Value = min
	}
}

func (s *accentSlider) getRatio(e *fyne.PointEvent) float64 {
	x := e.Position.X
	size := s.Size()
	if x > size.Width-sliderEndPad {
		return 1.0
	}
	if x < sliderEndPad {
		return 0.0
	}
	return float64(x-sliderEndPad) / float64(size.Width-sliderEndPad*2)
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

type accentSliderRenderer struct {
	slider *accentSlider
	track  *canvas.Rectangle
	active *canvas.Rectangle
	halo   *canvas.Circle
	ring   *canvas.Circle
	thumb  *canvas.Circle
}

func (s *accentSlider) CreateRenderer() fyne.WidgetRenderer {
	r := &accentSliderRenderer{
		slider: s,
		track:  canvas.NewRectangle(rgb(sliderTrackIn)),
		active: canvas.NewRectangle(rgb(accent)),
		halo:   &canvas.Circle{},
		ring:   &canvas.Circle{},
		thumb:  &canvas.Circle{},
	}
	r.track.CornerRadius = sliderTrackH / 2
	r.track.StrokeColor = rgb(sliderTrackEdge)
	r.track.StrokeWidth = 1
	r.active.CornerRadius = sliderTrackH / 2
	r.ring.StrokeWidth = 2
	r.Refresh()
	return r
}

func (r *accentSliderRenderer) Refresh() {
	s := r.slider
	th := s.Theme()
	v := fyne.CurrentApp().Settings().ThemeVariant()

	if s.disabled {
		r.thumb.FillColor = th.Color(theme.ColorNameDisabled, v)
		r.active.FillColor = th.Color(theme.ColorNameDisabled, v)
	} else {
		r.thumb.FillColor = rgb(textMain)
		r.active.FillColor = rgb(accent)
	}

	if s.hovered && !s.disabled {
		r.halo.FillColor = color.NRGBA{0x00, 0xB8, 0xFC, 0x4D} // accent at ~30%
	} else {
		r.halo.FillColor = color.Transparent
	}
	if s.focused && !s.disabled {
		r.ring.StrokeColor = th.Color(theme.ColorNameFocus, v)
	} else {
		r.ring.StrokeColor = color.Transparent
	}

	r.track.Refresh()
	r.active.Refresh()
	r.halo.Refresh()
	r.ring.Refresh()
	r.thumb.Refresh()

	s.clampValueToRange()
	r.Layout(s.Size())
	canvas.Refresh(s)
}

func (r *accentSliderRenderer) Layout(size fyne.Size) {
	trackY := (size.Height - sliderTrackH) / 2
	r.track.Move(fyne.NewPos(sliderEndPad, trackY))
	r.track.Resize(fyne.NewSize(size.Width-sliderEndPad*2, sliderTrackH))

	offset := r.getOffset(size.Width)
	activeW := offset - sliderEndPad
	if activeW < 0 {
		activeW = 0
	}
	r.active.Move(fyne.NewPos(sliderEndPad, trackY))
	r.active.Resize(fyne.NewSize(activeW, sliderTrackH))

	r.thumb.Move(fyne.NewPos(offset-sliderThumbD/2, (size.Height-sliderThumbD)/2))
	r.thumb.Resize(fyne.NewSquareSize(sliderThumbD))

	r.halo.Move(fyne.NewPos(offset-sliderHaloD/2, (size.Height-sliderHaloD)/2))
	r.halo.Resize(fyne.NewSquareSize(sliderHaloD))

	r.ring.Move(fyne.NewPos(offset-sliderRingD/2, (size.Height-sliderRingD)/2))
	r.ring.Resize(fyne.NewSquareSize(sliderRingD))
}

// getOffset returns the x position of the knob centre for the current value.
func (r *accentSliderRenderer) getOffset(width float32) float32 {
	s := r.slider
	if s.Value == s.Min || s.Min == s.Max {
		return sliderEndPad
	}
	ratio := float32((s.Value - s.Min) / (s.Max - s.Min))
	return ratio*(width-sliderEndPad*2) + sliderEndPad
}

func (r *accentSliderRenderer) MinSize() fyne.Size {
	return r.slider.MinSize()
}

func (r *accentSliderRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.track, r.active, r.halo, r.ring, r.thumb}
}

func (r *accentSliderRenderer) Destroy() {}
