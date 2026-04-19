package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"syscall"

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

	for ie := range ch {
		events := ie.events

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

				// Swap LeftAlt and LeftCtrl directly
				switch ev.Code {
				case evdev.KEY_LEFTALT:
					ev.Code = evdev.KEY_LEFTCTRL
				case evdev.KEY_LEFTCTRL:
					ev.Code = evdev.KEY_LEFTALT
				case evdev.KEY_TAB:
					ev.Code = evdev.KEY_LEFTSHIFT
				case evdev.KEY_CAPSLOCK:
					ev.Code = evdev.KEY_TAB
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

			// phys-Alt + Space + D -> Ctrl+Backspace (spacefn-gated, press-only).
			// Strip shift so Ctrl+Shift+D bookmark-all-tabs in Firefox never leaks.
			// Companion .inputrc/zshrc bindings map ^H to backward-kill-word for terminal parity.
			if ctrlHeld && (state == 1 || state == 3) && key == evdev.KEY_D {
				if ev.Value == 1 {
					if shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 0})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 1})
					oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_BACKSPACE, Value: 0})
					if shiftHeld {
						oe = append(oe, evdev.InputEvent{Type: evdev.EV_KEY, Code: evdev.KEY_LEFTSHIFT, Value: 1})
					}
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})
					state = 3
				}
				continue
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
					oe = append(oe, evdev.InputEvent{Type: ev.Type, Code: ev.Code, Value: 1}) // append extra key press
					oe = append(oe, evdev.InputEvent{Type: evdev.SYN_REPORT})                 // syn report
					state = 2                                                                 // fn bypass by repetition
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
