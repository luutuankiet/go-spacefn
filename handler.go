package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"syscall"
	"time"

	evdev "github.com/egorse/golang-evdev"
	"github.com/egorse/uinput"
)

func trace(str string) {
	if !monitor {
		return
	}
	fmt.Println(str)
}

func handleInputEvents(ch chan inputEvents) {
	// Create virtual keyboard
	path := "/dev/uinput"
	name := "go-spacefn"
	keyboard, err := uinput.CreateKeyboard(path, []byte(name))
	if err != nil {
		log.Fatalf("cannot create virtual keyboard %s, %s: %v", path, name, err)
	}
	defer keyboard.Close()

	// the state represents the fn state
	state := 0 // 0 - normal state, 1 - fn pressed but no decision yet, 2 - fn bypass by repetition, 3 - remap mode
	ctrlHeld := false  // virt LeftCtrl (phys LeftAlt after swap)
	shiftHeld := false // virt Shift
	altHeld := false   // virt LeftAlt (built-in phys LeftCtrl, external phys Win)
	// altSuppressed: we released virt Alt to the apps so a line-jump would not be
	// read as Alt+Home (Firefox: go to home page). The user's real release of the
	// key is swallowed while this is set, so apps never see a stray Alt.
	altSuppressed := false
	wTapped := false // phys-Alt+W press was consumed; swallow its repeat/release
	sTapped := false // phys-Ctrl+S press was consumed; swallow its repeat/release
	// Search key tap/hold state (see the Search intercept below).
	searchDown := false // Search held with no modifier: Super already sent to apps
	searchUsed := false // another key went down while Search was held
	searchAt := time.Time{}
	searchAsTab := false // Search pressed with a modifier held: plain Tab until release
	topRowAs := map[int]int{} // built-in F6-F10 currently down -> code sent for it

	for ie := range ch {
		events := ie.events
		// External keyboards get the same macros as the built-in one, keyed on the
		// virtual Ctrl/Alt state. Only the modifier remap below and the Search
		// tap/hold intercept differ (see the switch and the !ext gate).
		ext := ie.external

		if monitor {
			for _, ev := range events {
				fmt.Printf("inp: %v(%v, 0x%x) %v\n", evdev.ByEventType[int(ev.Type)][int(ev.Code)], int(ev.Type), int(ev.Code), ev.Value)
			}
			fmt.Println()
		}

		oe := make([]evdev.InputEvent, 0, 16)
		for _, ev := range events {
			ev.Time = syscall.Timeval{Sec: 0, Usec: 0}

			key := -1
			if int(ev.Type) == evdev.EV_KEY {
				key = int(ev.Code)

				// Modifier remap. Both keyboards: LeftAlt -> Ctrl, Tab -> Shift.
				// Built-in: LeftCtrl -> Alt (a plain swap).
				// External: Win -> Alt, Caps Lock -> Tab, LeftCtrl -> RightCtrl: a
				// plain Ctrl that no macro reads, and that cannot clear ctrlHeld
				// while LeftAlt is still down. The external keyboard sends no Super.
				switch {
				case ev.Code == evdev.KEY_LEFTALT:
					ev.Code = evdev.KEY_LEFTCTRL
				case ev.Code == evdev.KEY_LEFTCTRL && ext:
					ev.Code = evdev.KEY_RIGHTCTRL
				case ev.Code == evdev.KEY_LEFTCTRL:
					ev.Code = evdev.KEY_LEFTALT
				case ev.Code == evdev.KEY_TAB:
					ev.Code = evdev.KEY_LEFTSHIFT
				case ext && ev.Code == evdev.KEY_LEFTMETA:
					ev.Code = evdev.KEY_LEFTALT
				case ext && ev.Code == evdev.KEY_CAPSLOCK:
					ev.Code = evdev.KEY_TAB
				// The Search key (where Caps Lock usually sits) sends KEY_LEFTMETA, not
				// KEY_CAPSLOCK; its Tab mapping is the tap/hold intercept further down.
				}

				// Track virt modifier state (post-swap codes)
				if ev.Code == evdev.KEY_LEFTCTRL {
					if ev.Value == 1 {
						ctrlHeld = true
					} else if ev.Value == 0 {
						ctrlHeld = false
					}
				}
				if ev.Code == evdev.KEY_LEFTSHIFT || ev.Code == evdev.KEY_RIGHTSHIFT {
					if ev.Value == 1 {
						shiftHeld = true
					} else if ev.Value == 0 {
						shiftHeld = false
					}
				}
				if ev.Code == evdev.KEY_LEFTALT {
					if ev.Value == 1 {
						altHeld = true
					} else if ev.Value == 0 {
						altHeld = false
					}
					if altSuppressed {
						if ev.Value == 0 {
							altSuppressed = false
						}
						continue // apps already saw Alt released; drop the repeat/release
					}
				}
			}

			// Search key: tap = Tab, hold = Super.
			// Super is still needed for Super+drag window move/resize (Openbox) and
			// Super+0-9 desktops (LXQt), so Super goes down at once and Tab is sent on
			// release only when Search was tapped alone, under 300 ms. A drag or a
			// chord takes longer or presses a key, so it never leaves a stray Tab.
			// With Ctrl/Alt/Shift already held it is a plain Tab (Shift+Tab, Ctrl+Tab,
			// Alt+Tab) with normal repeat; no Super is sent, so Alt+Tab cycling is
			// not interrupted.
			if !ext && key == evdev.KEY_LEFTMETA {
				switch {
				case ev.Value == 1 && (ctrlHeld || altHeld || shiftHeld):
					searchAsTab = true
					ev.Code = evdev.KEY_TAB
					oe = append(oe, ev)
				case searchAsTab:
					ev.Code = evdev.KEY_TAB
					oe = append(oe, ev)
					if ev.Value == 0 {
						searchAsTab = false
					}
				case ev.Value == 1:
					searchDown, searchUsed, searchAt = true, false, time.Now()
					oe = append(oe, ev)
				case ev.Value == 0:
					oe = append(oe, ev)
					if searchDown && !searchUsed && time.Since(searchAt) < 300*time.Millisecond {
						oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_TAB, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_TAB, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					}
					searchDown = false
				}
				continue // Super autorepeat (value 2) is dropped
			}
			if searchDown && int(ev.Type) == evdev.EV_KEY && ev.Value == 1 {
				searchUsed = true
			}

			// phys-Alt + W -> Alt+W; phys-Alt + Shift + W -> Ctrl+W (close tab).
			// Ctrl+W on a bare phys-Alt+W closed tabs too easily, and Ctrl+Shift+W
			// closes the whole Firefox window. Works with or without Space held.
			// wTapped remembers that we consumed the press, so its release and
			// repeats are swallowed too and W never sticks down.
			if key == evdev.KEY_W && (wTapped || (ctrlHeld && !altHeld && ev.Value == 1)) {
				if ev.Value == 1 {
					if shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_W, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_W, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					} else {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_W, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_W, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					wTapped = true
				} else if ev.Value == 0 {
					wTapped = false
				}
				continue
			}

			// phys-Ctrl + S -> Ctrl+Shift+S, the area-screenshot hotkey in
			// ~/.xbindkeysrc (macOS-style, one hand). Apps see phys Ctrl as Alt, so
			// Alt is released first with a Ctrl tap in front of it: a bare Alt press
			// and release opens Firefox's menu bar. Normal layer only.
			if key == evdev.KEY_S && (sTapped || (altHeld && !ctrlHeld && state == 0 && ev.Value == 1)) {
				if ev.Value == 1 {
					if !altSuppressed {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
						altSuppressed = true
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					if !shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_S, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_S, Value: 0})
					if !shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					sTapped = true
				} else if ev.Value == 0 {
					sTapped = false
				}
				continue
			}

			// No intercept for phys-Alt + Space + J / K: the Fn layer turns J/K into
			// Down/Up while virt Ctrl is held, so apps get Ctrl+Down / Ctrl+Up.
			// Bottom / top of document is phys-Alt + Space + O / Y (Ctrl+End / Ctrl+Home).

			// External keyboard only: the word and line chords trade places, so the
			// word actions sit under the thumb on Win.
			//   Win (virt Alt)  + Space + H / L -> Ctrl+Left / Right (word jump)
			//   Win (virt Alt)  + Space + D     -> Alt+Backspace (delete word, ESC DEL)
			//   Alt (virt Ctrl) + Space + H / L -> Home / End
			//   Alt (virt Ctrl) + Space + D     -> Ctrl+Backspace (delete word)
			// Press-only, like every macro. A Win word jump releases Alt behind a
			// Ctrl tap (altSuppressed), the same trick as the built-in Home/End.
			if ext && (state == 1 || state == 3) && (ctrlHeld != altHeld) &&
				(key == evdev.KEY_H || key == evdev.KEY_L || key == evdev.KEY_D) {
				if ev.Value == 1 {
					tap := func(code int) {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: uint16(code), Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: uint16(code), Value: 0})
					}
					arrow := evdev.KEY_LEFT
					line := evdev.KEY_HOME
					if key == evdev.KEY_L {
						arrow = evdev.KEY_RIGHT
						line = evdev.KEY_END
					}
					if shiftHeld && key == evdev.KEY_D {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
					}
					switch {
					case altHeld && key == evdev.KEY_D:
						// Alt+Backspace; Alt may already be released by a word jump.
						if altSuppressed {
							oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 1})
						}
						tap(evdev.KEY_BACKSPACE)
						if altSuppressed {
							oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
						}
					case altHeld:
						if !altSuppressed {
							tap(evdev.KEY_LEFTCTRL)
							oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
							altSuppressed = true
						}
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
						tap(arrow)
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
					case key == evdev.KEY_D:
						tap(evdev.KEY_BACKSPACE) // Ctrl is held: Ctrl+Backspace
					default:
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
						tap(line)
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					}
					if shiftHeld && key == evdev.KEY_D {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
			}

			// phys-Ctrl + Space + H / L -> Home / End (start / end of line).
			// Apps see phys Ctrl as Alt, and Alt+Left/Right is browser back/forward, so
			// Alt is released first. A Ctrl tap goes in before the release: an Alt press
			// and release with nothing between them opens Firefox's menu bar.
			if altHeld && !ctrlHeld && (state == 1 || state == 3) && (key == evdev.KEY_H || key == evdev.KEY_L) {
				if ev.Value == 1 {
					target := uint16(evdev.KEY_HOME)
					if key == evdev.KEY_L {
						target = uint16(evdev.KEY_END)
					}
					if !altSuppressed {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
						altSuppressed = true
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: target, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: target, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
			}

			// spacefn + U / I -> Ctrl+Shift+Left / Ctrl+Shift+Right (highlight word).
			// Hardcoded modifiers so the shortcut works without requiring user to also press shift+alt.
			// Ctrl/Shift added only if not already held; restored to prior state after the arrow.
			if (state == 1 || state == 3) && (key == evdev.KEY_U || key == evdev.KEY_I) {
				if ev.Value == 1 {
					target := uint16(evdev.KEY_LEFT)
					if key == evdev.KEY_I {
						target = uint16(evdev.KEY_RIGHT)
					}
					if !ctrlHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					}
					if !shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: target, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: target, Value: 0})
					if !shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
					}
					if !ctrlHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
			}

			// phys-Alt + Space + D -> Alt+Backspace (delete word, spacefn-gated, press-only).
			// Alt+Backspace reaches terminals as ESC DEL, which every shell binds to
			// backward-kill-word by default, so it also works over SSH with no remote
			// config (same bytes as Mac Option+Delete). Virt Ctrl is let go around it
			// and restored; Shift is stripped so no Shift chord leaks into Firefox.
			if ctrlHeld && !altHeld && (state == 1 || state == 3) && key == evdev.KEY_D {
				if ev.Value == 1 {
					if shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					if shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
			}

			// phys-Ctrl + Space + D -> Ctrl+Backspace (the old phys-Alt chord, swapped).
			// Apps see phys Ctrl as Alt, so Alt is released first, behind a Ctrl tap,
			// exactly like the Home/End macro above (a bare Alt tap opens Firefox's menu bar).
			if altHeld && !ctrlHeld && (state == 1 || state == 3) && key == evdev.KEY_D {
				if ev.Value == 1 {
					if !altSuppressed {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTALT, Value: 0})
						altSuppressed = true
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTCTRL, Value: 0})
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
			}

			// Built-in top row F6-F10 -> brightness / mute / volume, like ChromeOS
			// (the keys are printed that way but reach X as plain F-keys). Space +
			// the key still sends the real F-key (identity entries in keymap.go).
			// topRowAs remembers what each press became so its release matches,
			// even if Space went down or up in between.
			if !ext && key >= evdev.KEY_F6 && key <= evdev.KEY_F10 {
				if ev.Value == 1 {
					out := key
					if state == 0 {
						out = topRowMedia[key]
					}
					topRowAs[key] = out
				}
				if out, held := topRowAs[key]; held && out != key {
					ev.Code = uint16(out)
					if ev.Value == 0 {
						delete(topRowAs, key)
					}
					oe = append(oe, ev)
					continue
				}
				if ev.Value == 0 {
					delete(topRowAs, key)
				}
			}

			// Existing fn key logic
			switch {
			case state != 1 && key == fnKey && ev.Value == 0 /* released */ :
				{
					state = 0 // normal
				}
			case state == 0 /* normal */ && key == fnKey && ev.Value == 1 /* pressed */ :
				{
					state = 1 // fn pressed but yet no decision
					continue  // skip current event
				}
			case state == 1 /* fn pressed but yet no decision */ && key == fnKey && ev.Value == 0 /* released */ :
				{
					oe = append(oe, evdev.InputEvent{Type: ev.Type, Code: ev.Code, Value: 1}) // append extra key press
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})                 // syn report
					state = 0                                                                 // normal
				}
			case state == 1 /* fn pressed but yet no decision */ && key == fnKey && ev.Value == 2 /* repeated */ :
				{
					// Swallow Space autorepeat while undecided. This used to switch to
					// bypass (state 2) and type a space, so holding Space longer than the
					// kernel repeat delay (250 ms on this keyboard) before the layer key
					// sent a plain h/j/k/l and skipped every Fn intercept. The space is
					// still typed on release if no mapped key was used. Cost: holding
					// Space no longer auto-repeats spaces.
					continue
				}
			case state == 1 /* fn pressed but yet no decision */ && key != fnKey && ev.Value == 1 /* pressed */ :
				{
					n, ok := keyMap[key]
					if ok {
						ev.Code = uint16(n)
						state = 3 // remap mode
					}
				}
			case state == 3 /* remap mode */ && key == fnKey:
				{
					continue // skip current event
				}
			case state == 3 /* remap mode */ && key != fnKey:
				{
					// WARN in remap mode we probably should skip non remapped keys but lets keep those for a while
					n, ok := keyMap[key]
					if ok {
						ev.Code = uint16(n)
					}
				}
			}

			oe = append(oe, ev)
		}
		events = oe

		if monitor {
			for _, ev := range events {
				fmt.Printf("out: %v(%v, 0x%x) %v\n", evdev.ByEventType[int(ev.Type)][int(ev.Code)], int(ev.Type), int(ev.Code), ev.Value)
			}
			fmt.Println()
		}

		// bypass
		b := new(bytes.Buffer)
		if err := binary.Write(b, binary.LittleEndian, &events); err != nil {
			log.Fatal(err)
		}
		buffer := b.Bytes()
		_, err := keyboard.File().Write(buffer)
		if err != nil {
			log.Fatal(err)
		}
	}
}
