package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"dotfilesd/plugin"
	pb "plugins/display/proto/display"
	"plugins/display/proto/display/displayconnect"
)

type displayService struct{}

// outputStatusFromXrandr parses an xrandr output line and returns the status.
// xrandr lines look like:
//
//	eDP connected (normal ...)       -> CONNECTED
//	DP-0 connected (normal ...)      -> CONNECTED
//	DisplayPort-1-1 connected primary 2560x1440+0+0 ... -> CONNECTED (primary)
//	HDMI-A-0 disconnected (...)      -> DISCONNECTED
func (s *displayService) parseXrandrOutput(ctx context.Context) (string, string, []*pb.Output, error) {
	pc := plugin.ExtractContext(ctx)
	if pc == nil {
		return "", "", nil, fmt.Errorf("no plugin context")
	}

	result, err := pc.Exec("DISPLAY=:0 xrandr 2>/dev/null")
	if err != nil {
		return "", "", nil, fmt.Errorf("xrandr failed: %w", err)
	}

	internal := ""
	external := ""
	var outputs []*pb.Output

	lines := strings.Split(result.Stdout, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// Skip resolution sub-lines and the "Screen 0:" header.
		// Only process lines where the second field is "connected" or "disconnected".
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		connState := fields[1]
		if connState != "connected" && connState != "disconnected" {
			continue
		}

		name := fields[0]

		status := pb.OutputStatus_OUTPUT_STATUS_DISCONNECTED
		if connState == "connected" {
			status = pb.OutputStatus_OUTPUT_STATUS_CONNECTED
		}

		primary := false
		resolution := ""

		// Parse rest of line for "primary" and resolution token.
		for _, token := range fields[2:] {
			if token == "primary" {
				primary = true
				continue
			}
			// Resolution is a token like "1920x1200" or "2560x1440+0+0".
			// Skip parenthesized tokens like "(normal" and standalone axis tokens.
			if resolution == "" && !strings.HasPrefix(token, "(") &&
				strings.Contains(token, "x") &&
				token[0] >= '0' && token[0] <= '9' {
				resolution = strings.Split(token, "+")[0]
			}
		}

		isInternal := strings.HasPrefix(name, "eDP") || name == "DP-0"

		outputs = append(outputs, &pb.Output{
			Name:       name,
			Status:     status,
			Primary:    primary,
			Resolution: resolution,
			Internal:   isInternal,
		})

		if status == pb.OutputStatus_OUTPUT_STATUS_CONNECTED && isInternal && internal == "" {
			internal = name
		}
		if status == pb.OutputStatus_OUTPUT_STATUS_CONNECTED && !isInternal && external == "" {
			external = name
		}
	}

	// Fallback: if we didn't find an eDP display but DP-0 is connected, it's internal
	if internal == "" {
		for _, o := range outputs {
			if o.Name == "DP-0" && o.Status == pb.OutputStatus_OUTPUT_STATUS_CONNECTED {
				internal = "DP-0"
				o.Internal = true
				break
			}
		}
	}

	return internal, external, outputs, nil
}

// modeLine is one resolution line from the `xrandr` block of a single output:
//
//	2560x1440     59.95 + 143.86*  120.00
type modeLine struct {
	Resolution string
	Rates      []float64
	Current    float64
}

// outputModes parses the mode lines of one output, resolving which rate is
// currently active (xrandr marks it with `*`).
func (s *displayService) outputModes(ctx context.Context, output string) ([]modeLine, error) {
	pc := plugin.ExtractContext(ctx)
	if pc == nil {
		return nil, fmt.Errorf("no plugin context")
	}

	result, err := pc.Exec("DISPLAY=:0 xrandr 2>/dev/null")
	if err != nil {
		return nil, fmt.Errorf("xrandr failed: %w", err)
	}

	var modes []modeLine
	inBlock := false
	for _, raw := range strings.Split(result.Stdout, "\n") {
		fields := strings.Fields(raw)
		if len(fields) >= 2 && (fields[1] == "connected" || fields[1] == "disconnected") {
			inBlock = fields[0] == output && fields[1] == "connected"
			continue
		}
		if !inBlock || len(fields) < 2 {
			continue
		}

		// Mode lines start with the resolution, e.g. "2560x1440".
		res := fields[0]
		if !strings.Contains(res, "x") || res[0] < '0' || res[0] > '9' {
			continue
		}

		m := modeLine{Resolution: res}
		for _, tok := range fields[1:] {
			current := strings.Contains(tok, "*")
			clean := strings.TrimRight(tok, "*+")
			// Interlaced modes carry an "i" suffix.
			clean = strings.TrimSuffix(clean, "i")
			rate, perr := strconv.ParseFloat(clean, 64)
			if perr != nil {
				continue
			}
			m.Rates = append(m.Rates, rate)
			if current {
				m.Current = rate
			}
		}
		modes = append(modes, m)
	}

	return modes, nil
}

// applyMaxRefresh pins output to the highest refresh rate advertised for its
// active resolution and returns a short "2560x1440@143.86Hz" note.
//
// `xrandr --auto` picks the EDID *preferred* timing, which on a 144 Hz gaming
// monitor is almost always its 60 Hz one, so every layout switch (and every
// hotplug) used to silently drop the external display back to 60 Hz even
// though `.docs/displays.md` promises it runs at 144. Doing it here keeps the
// rofi menu, `auto-external` and the udev hotplug trigger consistent.
func (s *displayService) applyMaxRefresh(ctx context.Context, output string) string {
	if output == "" {
		return ""
	}

	modes, err := s.outputModes(ctx, output)
	if err != nil {
		return ""
	}

	var active *modeLine
	for i := range modes {
		if modes[i].Current > 0 {
			active = &modes[i]
			break
		}
	}
	if active == nil {
		return ""
	}

	best := active.Current
	for _, r := range active.Rates {
		if r > best {
			best = r
		}
	}
	// Half a hertz of slack so 59.95/60.00 EDID rounding never causes a
	// pointless modeset.
	if best <= active.Current+0.5 {
		return fmt.Sprintf("%s@%.2fHz", active.Resolution, active.Current)
	}

	pc := plugin.ExtractContext(ctx)
	if pc == nil {
		return ""
	}

	cmd := fmt.Sprintf("DISPLAY=:0 xrandr --output %s --mode %s --rate %.2f", output, active.Resolution, best)
	res, err := pc.Exec(cmd)
	if err != nil || res.ExitCode != 0 {
		pc.Log().Warn("Display.applyMaxRefresh", "output", output, "cmd", cmd, "err", fmt.Sprint(err), "exit", res.ExitCode)
		return ""
	}

	pc.Log().Info("Display.applyMaxRefresh", "output", output, "resolution", active.Resolution, "rate", best, "was", active.Current)
	return fmt.Sprintf("%s@%.2fHz", active.Resolution, best)
}

func (s *displayService) GetOutputs(ctx context.Context, req *connect.Request[pb.GetOutputsRequest]) (*connect.Response[pb.GetOutputsResponse], error) {
	pc := plugin.ExtractContext(ctx)

	internal, external, outputs, err := s.parseXrandrOutput(ctx)
	if err != nil {
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), "Error:", err)
		}
		return connect.NewResponse(&pb.GetOutputsResponse{}), nil
	}

	active := s.detectActiveLayout(outputs)

	resp := &pb.GetOutputsResponse{
		Outputs:      outputs,
		Internal:     internal,
		External:     external,
		ActiveLayout: active,
	}

	if pc != nil {
		pc.Log().Info("Display.GetOutputs", "internal", internal, "external", external, "layout", active.String())
	}

	if pc != nil && pc.RenderOutput() {
		fmt.Fprintf(pc.Stdout(), "Internal: %s\nExternal: %s\nLayout: %s\n", internal, external, active.String())
		for _, o := range outputs {
			fmt.Fprintf(pc.Stdout(), "  %s: %s primary=%v res=%s\n", o.Name, o.Status.String(), o.Primary, o.Resolution)
		}
	}

	return connect.NewResponse(resp), nil
}

func (s *displayService) detectActiveLayout(outputs []*pb.Output) pb.DisplayLayout {
	internalOn := false
	externalOn := false

	for _, o := range outputs {
		if o.Status != pb.OutputStatus_OUTPUT_STATUS_CONNECTED {
			continue
		}
		if o.Internal || o.Name == "DP-0" || strings.HasPrefix(o.Name, "eDP") {
			internalOn = true
		} else {
			externalOn = true
		}
	}

	if internalOn && !externalOn {
		return pb.DisplayLayout_DISPLAY_LAYOUT_LAPTOP_ONLY
	}
	if externalOn && !internalOn {
		return pb.DisplayLayout_DISPLAY_LAYOUT_EXTERNAL_ONLY
	}
	if internalOn && externalOn {
		return pb.DisplayLayout_DISPLAY_LAYOUT_EXTENDED
	}
	return pb.DisplayLayout_DISPLAY_LAYOUT_UNSPECIFIED
}

func (s *displayService) SetLayout(ctx context.Context, req *connect.Request[pb.SetLayoutRequest]) (*connect.Response[pb.SetLayoutResponse], error) {
	pc := plugin.ExtractContext(ctx)
	layout := req.Msg.Layout

	internal, external, _, err := s.parseXrandrOutput(ctx)
	if err != nil {
		msg := fmt.Sprintf("Error detecting displays: %v", err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
	}

	if internal == "" {
		msg := "No internal display detected"
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
	}

	var cmd string
	var msg string

	prefix := "DISPLAY=:0 xrandr"
	switch layout {
	case pb.DisplayLayout_DISPLAY_LAYOUT_LAPTOP_ONLY:
		if external != "" {
			cmd = fmt.Sprintf("%s --output %s --auto --primary --output %s --off", prefix, internal, external)
		} else {
			cmd = fmt.Sprintf("%s --output %s --auto --primary", prefix, internal)
		}
		msg = "Switched to laptop only"
	case pb.DisplayLayout_DISPLAY_LAYOUT_EXTERNAL_ONLY:
		if external == "" {
			msg = "No external display detected"
			if pc != nil && pc.RenderOutput() {
				fmt.Fprintln(pc.Stderr(), msg)
			}
			return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
		}
		cmd = fmt.Sprintf("%s --output %s --auto --primary --output %s --off", prefix, external, internal)
		msg = "Switched to external only"
	case pb.DisplayLayout_DISPLAY_LAYOUT_EXTENDED:
		if external == "" {
			msg = "No external display detected"
			if pc != nil && pc.RenderOutput() {
				fmt.Fprintln(pc.Stderr(), msg)
			}
			return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
		}
		cmd = fmt.Sprintf("%s --output %s --auto --primary --output %s --auto --right-of %s", prefix, internal, external, internal)
		msg = "Switched to extended layout"
	case pb.DisplayLayout_DISPLAY_LAYOUT_MIRROR:
		if external == "" {
			msg = "No external display detected"
			if pc != nil && pc.RenderOutput() {
				fmt.Fprintln(pc.Stderr(), msg)
			}
			return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
		}
		cmd = fmt.Sprintf("%s --output %s --auto --primary --output %s --auto --same-as %s", prefix, internal, external, internal)
		msg = "Switched to mirrored layout"
	default:
		msg = "Unknown layout"
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: msg}), nil
	}

	if pc != nil {
		pc.Log().Info("Display.SetLayout", "layout", layout.String(), "cmd", cmd)
	}

	res, err := pc.Exec(cmd)
	if err != nil || res.ExitCode != 0 {
		errMsg := fmt.Sprintf("xrandr failed (exit=%d): %v", res.ExitCode, err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), errMsg)
		}
		return connect.NewResponse(&pb.SetLayoutResponse{Success: false, Message: errMsg}), nil
	}

	// xrandr --auto lands on the EDID preferred timing, so pin the external
	// display to the highest rate it offers at that resolution.
	if layout != pb.DisplayLayout_DISPLAY_LAYOUT_LAPTOP_ONLY {
		if note := s.applyMaxRefresh(ctx, external); note != "" {
			msg = fmt.Sprintf("%s (%s)", msg, note)
		}
	}

	if pc != nil && pc.RenderOutput() {
		fmt.Fprintln(pc.Stdout(), msg)
	}

	return connect.NewResponse(&pb.SetLayoutResponse{Success: true, Message: msg}), nil
}

func (s *displayService) AutoExternal(ctx context.Context, req *connect.Request[pb.AutoExternalRequest]) (*connect.Response[pb.AutoExternalResponse], error) {
	pc := plugin.ExtractContext(ctx)

	settle := int(req.Msg.SettleSeconds)
	if settle <= 0 {
		settle = 2
	}

	if pc != nil {
		pc.Log().Info("Display.AutoExternal", "settle", settle)
	}

	time.Sleep(time.Duration(settle) * time.Second)

	_, external, _, err := s.parseXrandrOutput(ctx)
	if err != nil {
		msg := fmt.Sprintf("Error detecting displays: %v", err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.AutoExternalResponse{Switched: false, Message: msg}), nil
	}

	if external == "" {
		msg := "No external display detected"
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stdout(), msg)
		}
		return connect.NewResponse(&pb.AutoExternalResponse{Switched: false, Message: msg}), nil
	}

	// Apply external-only layout
	internal, _, _, err := s.parseXrandrOutput(ctx)
	prefix := "DISPLAY=:0 xrandr"
	if err != nil || internal == "" {
		res, e := pc.Exec(fmt.Sprintf("%s --output %s --auto --primary", prefix, external))
		err = e
		if res.ExitCode != 0 {
			err = fmt.Errorf("exit code %d", res.ExitCode)
		}
	} else {
		res, e := pc.Exec(fmt.Sprintf("%s --output %s --auto --primary --output %s --off", prefix, external, internal))
		err = e
		if res.ExitCode != 0 {
			err = fmt.Errorf("exit code %d", res.ExitCode)
		}
	}

	if err != nil {
		msg := fmt.Sprintf("Failed to switch to external: %v", err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.AutoExternalResponse{Switched: false, External: external, Message: msg}), nil
	}

	msg := fmt.Sprintf("Auto-switched to external only: %s", external)
	if note := s.applyMaxRefresh(ctx, external); note != "" {
		msg = fmt.Sprintf("%s (%s)", msg, note)
	}
	if pc != nil && pc.RenderOutput() {
		fmt.Fprintln(pc.Stdout(), msg)
	}

	return connect.NewResponse(&pb.AutoExternalResponse{Switched: true, External: external, Message: msg}), nil
}

func (s *displayService) AutorandrTrigger(ctx context.Context, req *connect.Request[pb.AutorandrTriggerRequest]) (*connect.Response[pb.AutorandrTriggerResponse], error) {
	pc := plugin.ExtractContext(ctx)

	settle := int(req.Msg.SettleSeconds)
	if settle <= 0 {
		settle = 1
	}

	if pc != nil {
		pc.Log().Info("Display.AutorandrTrigger", "settle", settle)
	}

	time.Sleep(time.Duration(settle) * time.Second)

	internal, external, _, err := s.parseXrandrOutput(ctx)
	if err != nil {
		msg := fmt.Sprintf("Error detecting displays: %v", err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.AutorandrTriggerResponse{
			ExternalConnected: false,
			LayoutApplied:     pb.DisplayLayout_DISPLAY_LAYOUT_UNSPECIFIED,
			Message:           msg,
		}), nil
	}

	if internal == "" {
		internal = "DP-0"
	}

	prefix := "DISPLAY=:0 xrandr"
	if external != "" {
		res, e := pc.Exec(fmt.Sprintf("%s --output %s --auto --primary --output %s --off", prefix, external, internal))
		err = e
		if res.ExitCode != 0 {
			err = fmt.Errorf("exit code %d", res.ExitCode)
		}
		if err != nil {
			msg := fmt.Sprintf("Failed to switch to external: %v", err)
			if pc != nil && pc.RenderOutput() {
				fmt.Fprintln(pc.Stderr(), msg)
			}
			return connect.NewResponse(&pb.AutorandrTriggerResponse{
				ExternalConnected: true,
				LayoutApplied:     pb.DisplayLayout_DISPLAY_LAYOUT_EXTERNAL_ONLY,
				Message:           msg,
			}), nil
		}
		msg := fmt.Sprintf("External plugged in: switched to %s only", external)
		if note := s.applyMaxRefresh(ctx, external); note != "" {
			msg = fmt.Sprintf("%s (%s)", msg, note)
		}
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stdout(), msg)
		}
		return connect.NewResponse(&pb.AutorandrTriggerResponse{
			ExternalConnected: true,
			LayoutApplied:     pb.DisplayLayout_DISPLAY_LAYOUT_EXTERNAL_ONLY,
			Message:           msg,
		}), nil
	}

	res, e := pc.Exec(fmt.Sprintf("%s --output %s --auto --primary", prefix, internal))
	err = e
	if res.ExitCode != 0 {
		err = fmt.Errorf("exit code %d", res.ExitCode)
	}
	if err != nil {
		msg := fmt.Sprintf("Failed to switch to internal: %v", err)
		if pc != nil && pc.RenderOutput() {
			fmt.Fprintln(pc.Stderr(), msg)
		}
		return connect.NewResponse(&pb.AutorandrTriggerResponse{
			ExternalConnected: false,
			LayoutApplied:     pb.DisplayLayout_DISPLAY_LAYOUT_LAPTOP_ONLY,
			Message:           msg,
		}), nil
	}

	msg := fmt.Sprintf("External unplugged: switched to %s only", internal)
	if pc != nil && pc.RenderOutput() {
		fmt.Fprintln(pc.Stdout(), msg)
	}

	return connect.NewResponse(&pb.AutorandrTriggerResponse{
		ExternalConnected: false,
		LayoutApplied:     pb.DisplayLayout_DISPLAY_LAYOUT_LAPTOP_ONLY,
		Message:           msg,
	}), nil
}

func main() {
	svc := &displayService{}
	path, handler := displayconnect.NewDisplayServiceHandler(svc)

	plugin.Serve(plugin.Config{
		Name:        "display",
		DisplayName: "Display",
		Version:     "1.0.0",
		Description: "Display output management via xrandr — detects internal/external displays and switches layouts",
		Services: []plugin.Service{
			{
				Name:        "display.DisplayService",
				Description: "Display output management API (xrandr wrapper)",
				Path:        path,
				Handler:     handler,
			},
		},
	})
}
