/*
 * Copyright (C) 2017 ~ 2018 Deepin Technology Co., Ltd.
 *
 * Author:     jouyouyun <jouyouwen717@gmail.com>
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package display

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sync"

	"pkg.deepin.io/gir/gio-2.0"
	displayBl "pkg.deepin.io/lib/backlight/display"
	dbus1 "pkg.deepin.io/lib/dbus1"
	"pkg.deepin.io/lib/utils"

	"pkg.deepin.io/dde/startdde/display/brightness"
)

const (
	wlcomScreenService = "top.gxde.Wlcom.Screen"
	wlcomScreenPath    = "/top/gxde/Wlcom/Screen"
	wlcomScreenIface   = "top.gxde.Wlcom.Screen"
	wlcomLegacyService = "com.kylin.Wlcom"
	wlcomLegacyPath    = "/com/kylin/Wlcom/Output"
	wlcomLegacyIface   = "com.kylin.Wlcom.Output"

	// Keep the same 5% step as ChangeBrightness on X11.
	wlcomBrightnessStep = 5

	controlCenterSchemaId  = "com.deepin.dde.control-center"
	gsKeyBrightnessMinimum = "brightness-minimum"
)

var (
	controlCenterSettingsOnce sync.Once
	controlCenterSettings     *gio.Settings
)

// minimumBrightness returns the control center's configurable brightness
// lower bound as a ratio, shared by the sliders and the brightness keys.
func minimumBrightness() float64 {
	controlCenterSettingsOnce.Do(func() {
		gs, err := utils.CheckAndNewGSettings(controlCenterSchemaId)
		if err != nil {
			logger.Warningf("get gsettings %s failed: %v", controlCenterSchemaId, err)
			return
		}
		controlCenterSettings = gs
	})
	if controlCenterSettings == nil {
		return 0
	}
	return controlCenterSettings.GetDouble(gsKeyBrightnessMinimum)
}

func clampBrightness(value float64) float64 {
	return clampBrightnessWithMin(value, minimumBrightness())
}

func clampBrightnessWithMin(value, min float64) float64 {
	if min < 0 || min > 1 {
		min = 0
	}
	if value < min {
		return min
	}
	if value > 1 {
		return 1
	}
	return value
}

type wlcomOutput struct {
	Name       string
	Brightness int
	Enabled    bool
	Primary    bool
}

type wlcomOutputEntry struct {
	Name   string
	Config string
}

func isWaylandSession() bool {
	if os.Getenv("XDG_SESSION_TYPE") == "wayland" {
		return true
	}
	return os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("XDG_SESSION_TYPE") != "x11"
}

// listWlcomOutputs reads the compositor's outputs and their current brightness
// percentage from flakewm.
func listWlcomOutputs() ([]wlcomOutput, error) {
	conn, err := dbus1.SessionBus()
	if err != nil {
		return nil, err
	}

	var entries []wlcomOutputEntry
	err = conn.Object(wlcomLegacyService, wlcomLegacyPath).
		Call(wlcomLegacyIface+".ListAllOutputs", 0).Store(&entries)
	if err != nil {
		return nil, err
	}

	var outputs []wlcomOutput
	for _, entry := range entries {
		var cfg struct {
			Brightness int  `json:"brightness"`
			Enabled    bool `json:"enabled"`
			Primary    bool `json:"primary"`
		}
		if err := json.Unmarshal([]byte(entry.Config), &cfg); err != nil {
			logger.Warningf("unmarshal flakewm output %q config failed: %v", entry.Name, err)
			continue
		}
		outputs = append(outputs, wlcomOutput{
			Name:       entry.Name,
			Brightness: cfg.Brightness,
			Enabled:    cfg.Enabled,
			Primary:    cfg.Primary,
		})
	}
	return outputs, nil
}

func setWlcomBrightness(name string, percent int) error {
	conn, err := dbus1.SessionBus()
	if err != nil {
		return err
	}
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	return conn.Object(wlcomScreenService, wlcomScreenPath).
		Call(wlcomScreenIface+".SetScreenBrightness", 0, name, int32(percent)).Store()
}

// wlcomOutputForName maps a com.deepin.daemon.Display output name to a flakewm
// output. X11 RandR names (e.g. XWAYLAND0) do not match flakewm DRM names
// (e.g. eDP-1), so fall back to the primary output or positional mapping.
func (dpy *Manager) wlcomOutputForName(name string, outputs []wlcomOutput) (wlcomOutput, bool) {
	if len(outputs) == 0 {
		return wlcomOutput{}, false
	}
	var primary wlcomOutput
	for _, o := range outputs {
		if o.Name == name {
			return o, true
		}
		if o.Enabled && o.Primary && primary.Name == "" {
			primary = o
		}
	}
	if name == "" || (dpy != nil && name == dpy.Primary) {
		if primary.Name != "" {
			return primary, true
		}
		for _, o := range outputs {
			if o.Enabled {
				return o, true
			}
		}
	}
	if dpy != nil {
		for i, info := range dpy.outputInfos {
			if info.Name == name && i < len(outputs) {
				return outputs[i], true
			}
		}
	}
	return wlcomOutput{}, false
}

// hardwareBacklightController returns the kernel backlight controller to drive
// on Wayland. Prefer firmware/ACPI backlight over raw when multiple exist.
func hardwareBacklightController() *displayBl.Controller {
	ctrls := brightness.GetBacklightControllers()
	if len(ctrls) == 0 {
		return nil
	}
	for _, c := range ctrls {
		if c.Type == displayBl.ControllerTypeFirmware {
			return c
		}
	}
	return ctrls[0]
}

// resetWlcomSoftBrightness keeps flakewm's gamma brightness at 100% when the
// kernel backlight is used, so the two do not multiply each other.
func resetWlcomSoftBrightness(outputs []wlcomOutput) error {
	for _, o := range outputs {
		if o.Enabled && o.Brightness != 100 {
			if err := setWlcomBrightness(o.Name, 100); err != nil {
				return err
			}
		}
	}
	return nil
}

func setWlcomHardwareBrightness(outputs []wlcomOutput,
	controller *displayBl.Controller, value float64) error {
	if err := resetWlcomSoftBrightness(outputs); err != nil {
		return err
	}
	return brightness.SetHardwareBrightness(controller, value)
}

func (dpy *Manager) updateWlcomBrightnessMap(percent int, names ...string) {
	changed := false
	value := float64(percent) / 100.0
	update := func(name string) {
		if name == "" || dpy.Brightness[name] == value {
			return
		}
		dpy.Brightness[name] = value
		changed = true
	}
	for _, name := range names {
		update(name)
	}
	if changed {
		dpy.notifyBrightnessChange()
	}
}

// syncWlcomBrightness refreshes dpy.Brightness from the kernel backlight (when
// available) or flakewm so property readers and OSD see the effective
// brightness. Values are stored under both flakewm output names and X11 RandR
// names because OSD looks up Brightness[Primary].
func (dpy *Manager) syncWlcomBrightness() error {
	outputs, err := listWlcomOutputs()
	if err != nil {
		return err
	}
	controller := hardwareBacklightController()
	useHW := false
	hwPercent := 0
	if controller != nil {
		if value, err := brightness.GetHardwareBrightness(controller); err == nil {
			hwPercent = int(math.Round(value * 100))
			if err := resetWlcomSoftBrightness(outputs); err == nil {
				useHW = true
				for i := range outputs {
					outputs[i].Brightness = 100
				}
			} else {
				logger.Warningf("failed to reset flakewm soft brightness: %v", err)
			}
		}
	}
	dpy.brightnessMutex.Lock()
	defer dpy.brightnessMutex.Unlock()
	if useHW {
		names := []string{dpy.Primary}
		for _, o := range outputs {
			names = append(names, o.Name)
		}
		for _, info := range dpy.outputInfos {
			names = append(names, info.Name)
		}
		dpy.updateWlcomBrightnessMap(hwPercent, names...)
		return nil
	}
	changed := false
	update := func(name string, percent int) {
		value := float64(percent) / 100.0
		if dpy.Brightness[name] != value {
			dpy.Brightness[name] = value
			changed = true
		}
	}
	for _, o := range outputs {
		update(o.Name, o.Brightness)
	}
	for _, info := range dpy.outputInfos {
		if o, ok := dpy.wlcomOutputForName(info.Name, outputs); ok {
			update(info.Name, o.Brightness)
		}
	}
	if changed {
		dpy.notifyBrightnessChange()
	}
	return nil
}

func (dpy *Manager) changeWlcomBrightness(raised bool) error {
	outputs, err := listWlcomOutputs()
	if err != nil {
		return err
	}
	step := -wlcomBrightnessStep
	if raised {
		step = wlcomBrightnessStep
	}
	if controller := hardwareBacklightController(); controller != nil {
		if value, err := brightness.GetHardwareBrightness(controller); err == nil {
			target := clampBrightness(value + float64(step)/100.0)
			if err := setWlcomHardwareBrightness(outputs, controller, target); err == nil {
				return dpy.syncWlcomBrightness()
			}
			logger.Warning("failed to set hardware backlight, falling back to soft brightness")
		}
	}
	for _, o := range outputs {
		if !o.Enabled {
			continue
		}
		value := int(math.Round(clampBrightness(float64(o.Brightness+step)/100.0) * 100))
		if err := setWlcomBrightness(o.Name, value); err != nil {
			logger.Warningf("failed to set flakewm brightness for %s: %v", o.Name, err)
		}
	}
	return dpy.syncWlcomBrightness()
}

type InvalidOutputNameError struct {
	Name string
}

func (err InvalidOutputNameError) Error() string {
	return fmt.Sprintf("invalid output name %q", err.Name)
}

func (dpy *Manager) saveBrightness() {
	dpy.brightnessMutex.RLock()
	jsonStr := jsonMarshal(dpy.Brightness)
	dpy.brightnessMutex.RUnlock()
	dpy.setting.SetString(gsKeyBrightness, jsonStr)
}

func (dpy *Manager) ChangeBrightness(raised bool) {
	if isWaylandSession() {
		if err := dpy.changeWlcomBrightness(raised); err == nil {
			dpy.saveBrightness()
			return
		}
		logger.Debug("flakewm brightness bridge unavailable, falling back to X11 path")
	}

	var step float64 = 0.05
	if !raised {
		step = -step
	}

	for _, info := range dpy.outputInfos {
		dpy.brightnessMutex.RLock()
		v, ok := dpy.Brightness[info.Name]
		dpy.brightnessMutex.RUnlock()
		if !ok {
			v = 1.0
		}

		var br float64
		setBr := true

		if blCtrl, err := brightness.GetBacklightController(info.Id, dpy.conn); err != nil {
			logger.Debugf("get output %q backlight controller failed: %v", info.Name, err)
		} else {
			max := blCtrl.MaxBrightness
			cur, err := blCtrl.GetBrightness()
			if err == nil {
				// TODO: Some drivers will also set the brightness when the brightness up/down key is pressed
				hv := float64(cur) / float64(max)
				avg := (v + hv) / 2
				delta := (v - hv) / avg
				logger.Debugf("v: %g, hv: %g, avg: %g delta: %g", v, hv, avg, delta)

				if math.Abs(delta) > 0.05 {
					logger.Debug("backlight actual brightness is not set")
					setBr = false
					br = hv
				}
			}
		}

		if setBr {
			br = clampBrightness(v + step)
			logger.Debug("[changeBrightness] will set to:", info.Name, br)
			dpy.brightnessMutex.Lock()
			dpy.doSetBrightness(br, info.Name)
			dpy.brightnessMutex.Unlock()
		} else {
			logger.Debug("[changeBrightness] will update to:", info.Name, br)
			dpy.brightnessMutex.Lock()
			dpy.doSetBrightnessFake(br, info.Name)
			dpy.brightnessMutex.Unlock()
		}
	}

	dpy.saveBrightness()
}

func (dpy *Manager) getSavedBrightnessTable() (map[string]float64, error) {
	value := dpy.setting.GetString(gsKeyBrightness)
	if value == "" {
		return nil, nil
	}
	var result map[string]float64
	err := json.Unmarshal([]byte(value), &result)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (dpy *Manager) initBrightness() {
	if isWaylandSession() {
		if err := dpy.syncWlcomBrightness(); err == nil {
			return
		}
	}

	brightnessTable, err := dpy.getSavedBrightnessTable()
	if err != nil {
		logger.Warning(err)
	}

	for _, info := range dpy.outputInfos {
		if _, ok := brightnessTable[info.Name]; ok {
			continue
		}

		if brightnessTable == nil {
			brightnessTable = make(map[string]float64)
		}
		brightnessTable[info.Name] = 1
	}

	for name, value := range brightnessTable {
		err = dpy.doSetBrightness(value, name)
		if err != nil {
			logger.Warning(err)
		}
	}
}

func (dpy *Manager) doSetBrightnessAux(fake bool, value float64, name string) error {
	if !fake {
		value = clampBrightness(value)
	}
	if isWaylandSession() {
		if outputs, err := listWlcomOutputs(); err == nil {
			if controller := hardwareBacklightController(); controller != nil {
				if fake {
					dpy.updateWlcomBrightnessMap(int(math.Round(value*100)), name)
					return nil
				}
				if err := setWlcomHardwareBrightness(outputs, controller, value); err == nil {
					names := []string{name, dpy.Primary}
					for _, o := range outputs {
						names = append(names, o.Name)
					}
					for _, info := range dpy.outputInfos {
						names = append(names, info.Name)
					}
					dpy.updateWlcomBrightnessMap(int(math.Round(value*100)), names...)
					return nil
				}
				logger.Warning("failed to set hardware backlight, falling back to soft brightness")
			}
			o, ok := dpy.wlcomOutputForName(name, outputs)
			if !ok {
				// Unmapped X11 output: keep local state only, do not touch
				// X11 RandR gamma or hardware backlight on Wayland.
				dpy.Brightness[name] = value
				dpy.notifyBrightnessChange()
				return nil
			}
			if !fake {
				if err := setWlcomBrightness(o.Name, int(math.Round(value*100))); err != nil {
					logger.Warningf("failed to set flakewm brightness for %s: %v", o.Name, err)
					return err
				}
			}
			if dpy.Brightness[o.Name] == value && dpy.Brightness[name] == value {
				return nil
			}
			dpy.Brightness[o.Name] = value
			dpy.Brightness[name] = value
			dpy.notifyBrightnessChange()
			return nil
		}
	}

	info := dpy.outputInfos.QueryByName(name)
	if info.Name == "" {
		return InvalidOutputNameError{name}
	}

	if !fake {
		isBuiltin := isBuiltinOutput(name)
		err := brightness.Set(value, dpy.setting.GetString(gsKeySetter), isBuiltin,
			info.Id, dpy.conn)
		if err != nil {
			logger.Warningf("failed to set brightness to %v for %s: %v", value, name, err)
			return err
		}
	}

	oldValue := dpy.Brightness[name]
	if oldValue == value {
		return nil
	}

	// update brightness of the output
	dpy.Brightness[name] = value
	dpy.notifyBrightnessChange()
	return nil
}

func (dpy *Manager) doSetBrightness(value float64, name string) error {
	return dpy.doSetBrightnessAux(false, value, name)
}

func (dpy *Manager) doSetBrightnessFake(value float64, name string) error {
	return dpy.doSetBrightnessAux(true, value, name)
}
