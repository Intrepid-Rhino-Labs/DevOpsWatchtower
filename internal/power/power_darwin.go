//go:build darwin && cgo

package power

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/pwr_mgt/IOPMLib.h>
#include <IOKit/IOMessage.h>

extern void wtPowerEvent(int kind);

static io_connect_t wt_root = MACH_PORT_NULL;
static IONotificationPortRef wt_port = NULL;
static io_object_t wt_notifier;
static CFRunLoopRef wt_loop = NULL;
static volatile int wt_stopping = 0;

// The kinds wtPowerEvent gets.
enum { WT_SLEEP = 1, WT_WAKE = 2 };

static void wt_callback(void *ref, io_service_t service, natural_t type, void *arg) {
	switch (type) {
	case kIOMessageCanSystemSleep: // idle sleep asks first; never hold it up
		IOAllowPowerChange(wt_root, (long)arg);
		break;
	case kIOMessageSystemWillSleep: // sleep is coming whatever we answer; it waits until we allow it
		wtPowerEvent(WT_SLEEP);
		IOAllowPowerChange(wt_root, (long)arg);
		break;
	case kIOMessageSystemWillNotSleep:
	case kIOMessageSystemHasPoweredOn:
		wtPowerEvent(WT_WAKE);
		break;
	}
}

// wt_power_run registers for sleep and wake and runs this thread's run loop until wt_power_stop.
static int wt_power_run(void) {
	wt_root = IORegisterForSystemPower(NULL, &wt_port, wt_callback, &wt_notifier);
	if (wt_root == MACH_PORT_NULL) return -1;
	wt_loop = CFRunLoopGetCurrent();
	CFRunLoopAddSource(wt_loop, IONotificationPortGetRunLoopSource(wt_port), kCFRunLoopDefaultMode);
	while (!wt_stopping) CFRunLoopRunInMode(kCFRunLoopDefaultMode, 60, false);
	IODeregisterForSystemPower(&wt_notifier);
	IOServiceClose(wt_root);
	IONotificationPortDestroy(wt_port);
	return 0;
}

static void wt_power_reset(void) {
	wt_stopping = 0;
	wt_loop = NULL;
}

static void wt_power_stop(void) {
	wt_stopping = 1;
	if (wt_loop != NULL) CFRunLoopStop(wt_loop);
}
*/
import "C"

import (
	"context"
	"errors"
	"runtime"
	"sync"
)

// Supported says whether Watch reports anything on this build.
const Supported = true

var (
	mu      sync.Mutex
	handler *Handler
	running context.Context
)

//export wtPowerEvent
func wtPowerEvent(kind C.int) {
	mu.Lock()
	h, ctx := handler, running
	mu.Unlock()
	if h == nil {
		return
	}
	switch kind {
	case C.WT_SLEEP:
		if h.Sleep != nil {
			h.Sleep(ctx)
		}
	case C.WT_WAKE:
		if h.Wake != nil {
			h.Wake()
		}
	}
}

// Watch calls h around each sleep until ctx ends. One Watch runs at a time in a process.
func Watch(ctx context.Context, h Handler) error {
	mu.Lock()
	if handler != nil {
		mu.Unlock()
		return errors.New("power: already watching")
	}
	handler, running = &h, ctx
	mu.Unlock()
	defer func() {
		mu.Lock()
		handler, running = nil, nil
		mu.Unlock()
	}()
	C.wt_power_reset()
	done := make(chan int, 1)
	go func() {
		// The run loop and the notifications belong to one OS thread.
		runtime.LockOSThread()
		done <- int(C.wt_power_run())
	}()
	select {
	case rc := <-done:
		if rc != 0 {
			return errors.New("power: IORegisterForSystemPower failed")
		}
		return nil
	case <-ctx.Done():
		C.wt_power_stop()
		<-done
		return nil
	}
}
