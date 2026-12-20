package main

import (
	"flag"
	"log"
	"sync"
	"time"

	evdev "github.com/egorse/golang-evdev"
)

var device_glob = "/dev/input/event*"

// Every keyboard gets the macros and the Space-Fn layer. The modifier remap
// differs: built-in swaps LeftCtrl/LeftAlt and has Search tap->Tab; any other
// keyboard is external, where LeftAlt->Ctrl, Win->Alt, LeftCtrl->RightCtrl
// (plain Ctrl), Caps Lock->Tab (see the switch in handler.go), and the
// Space+H/L/D word and line chords are swapped between Win and Alt.
// Tab->Shift on both.
const internalName = "AT Translated Set 2 keyboard"
const virtualName = "go-spacefn" // our own uinput device; grabbing it would loop

var monitor = false
var fnKey = evdev.KEY_SPACE
var keyMap = keyMap1
var ok = false

func main() {

	// appears we might start up faster than input device flushed
	// fully by the host and thats triggers some odd repetitions
	time.Sleep(1 * time.Second)

	flag.BoolVar(&monitor, "monitor", monitor, "monitor events")
	flag.BoolVar(&ok, "ok", ok, "assume all is ok - ignore absent device")
	flag.Parse()

	// Run processing
	ch := make(chan inputEvents, 32)
	var wg1 sync.WaitGroup
	wg1.Add(1)
	go func() {
		defer wg1.Done()
		handleInputEvents(ch)
	}()

	// Hotplug: rescan every 2 s and open keyboards not seen yet.
	// opened: grabbed and being read. skipped: looked at, not a keyboard we want.
	// A path that disappears is forgotten, so a device that reuses it is examined again.
	var mu sync.Mutex
	opened := map[string]bool{}
	skipped := map[string]bool{}

	for {
		paths, err := evdev.ListInputDevicePaths(device_glob)
		if err != nil {
			log.Printf("list %s: %v", device_glob, err)
		}
		present := map[string]bool{}
		for _, p := range paths {
			present[p] = true
		}

		mu.Lock()
		for p := range skipped {
			if !present[p] {
				delete(skipped, p)
			}
		}
		for _, path := range paths {
			if opened[path] || skipped[path] {
				continue
			}
			dev, err := evdev.Open(path)
			if err != nil {
				skipped[path] = true
				continue
			}
			external, use := classify(dev)
			if !use {
				dev.File.Close()
				skipped[path] = true
				continue
			}
			if err := dev.Grab(); err != nil {
				log.Printf("cannot grab %s, %s: %v", dev.Fn, dev.Name, err)
				dev.File.Close()
				skipped[path] = true
				continue
			}
			log.Printf("using %s, %s (external=%v)", dev.Fn, dev.Name, external)
			opened[path] = true
			ok = true

			// Push this device's events to the handler until it goes away.
			go func(dev *evdev.InputDevice, external bool) {
				defer func() {
					dev.Release()
					dev.File.Close()
					mu.Lock()
					delete(opened, dev.Fn)
					mu.Unlock()
				}()
				for {
					events, err := dev.Read()
					if err != nil {
						log.Printf("closed %s, %s: %v", dev.Fn, dev.Name, err)
						return
					}
					ch <- inputEvents{dev, events, external}
				}
			}(dev, external)
		}
		mu.Unlock()

		if !ok {
			// You might have to run as sudo or being in proper group (i.e. input)
			log.Fatal("no keyboard opened on first scan!!! permissions issues?")
		}
		time.Sleep(2 * time.Second)
	}
}

// classify decides whether to grab dev, and whether it is the external kind.
// Media-key and power-button devices are skipped: they carry no Space key,
// so the Fn layer has nothing to do with them and grabbing them gains nothing.
func classify(dev *evdev.InputDevice) (external bool, use bool) {
	if dev.Name == internalName {
		return false, true
	}
	if dev.Name == virtualName || !hasKeyboardCapabilities(dev) {
		return false, false
	}
	// Capabilities, not CapabilitiesFlat: golang-evdev v0.5.0 never fills the flat map.
	for capType, codes := range dev.Capabilities {
		if capType.Type != evdev.EV_KEY {
			continue
		}
		for _, c := range codes {
			if c.Code == evdev.KEY_SPACE {
				return true, true
			}
		}
	}
	return false, false
}

// The hasKeyboardCapabilities return true, if the device has keyboard capabilities
// needed for this application.
// This might select mouses as well, so technically we could even remap mouse buttons.
// But for performance reasons we will try to ignore pointing devices (EV_REL, EV_ABS).
// ATM its not clear would it affects some combo keyboards (i.e. notebook?)
func hasKeyboardCapabilities(dev *evdev.InputDevice) bool {
	requires := []int{evdev.EV_MSC, evdev.EV_KEY, evdev.EV_SYN}
	avoids := []int{evdev.EV_REL, evdev.EV_ABS}

	hasCapability := func(cap int) bool {
		for c := range dev.Capabilities {
			if c.Type == cap {
				return true
			}
		}
		return false
	}

	for _, cap := range requires {
		if !hasCapability(cap) {
			return false
		}
	}

	for _, cap := range avoids {
		if hasCapability(cap) {
			return false
		}
	}

	return true
}

type inputEvents struct {
	dev      *evdev.InputDevice
	events   []evdev.InputEvent
	external bool // keys as labelled; Space-Fn layer only (see classify)
}
