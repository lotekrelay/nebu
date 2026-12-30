package daemon

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// customRuntimeUsers reports every slot or live instance currently referencing runtimeID.
func (d *Daemon) customRuntimeUsers(runtimeID string) []string {
	var users []string
	if d.Slots != nil {
		for _, s := range d.Slots.List() {
			if s.GetRuntimeId() == runtimeID || s.GetRequest().GetRuntimeId() == runtimeID {
				users = append(users, "slot:"+s.GetName())
			}
		}
	}
	if d.Instances != nil {
		for _, in := range d.Instances.List(true) {
			if in.GetRuntimeId() == runtimeID && !instances.Terminal(in.GetState()) {
				users = append(users, "instance:"+in.GetName())
			}
		}
	}
	return users
}

// loopbackDaemonBaseURL returns the local loopback HTTP(S) base URL where the daemon's
// /_runtime/* bridge endpoints are reachable by child processes.
func (d *Daemon) loopbackDaemonBaseURL() string {
	addr := cmp.Or(d.addr, d.Config.GetListen())
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if d.secure {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, port))
}

// mintCustomRuntimeEnv mints an ephemeral scoped NEBU_RUNTIME_TOKEN and NEBU_* bridge URLs
// for a custom runtime instance, inheriting tool server grants from its slot or route profile.
func (d *Daemon) mintCustomRuntimeEnv(_ context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec) (map[string]string, func()) {
	if d.Gateway == nil || spec == nil {
		return nil, nil
	}
	baseURL := d.loopbackDaemonBaseURL()
	if baseURL == "" {
		return nil, nil
	}
	var (
		toolServers   []string
		mutatingTools bool
	)
	if profile := rec.GetRequest().GetRouteProfile(); profile != nil {
		toolServers = append(toolServers, profile.GetToolServers()...)
		mutatingTools = profile.GetMutatingTools()
	}
	if len(toolServers) == 0 && rec.GetSlotId() != "" && d.Slots != nil {
		if sl, _, err := d.Slots.Get(rec.GetSlotId()); err == nil {
			if p := sl.GetProfile(); p != nil {
				toolServers = append(toolServers, p.GetToolServers()...)
				mutatingTools = p.GetMutatingTools()
			}
		}
	}
	return d.Gateway.MintRuntimeEnv(rec, spec, baseURL, toolServers, mutatingTools)
}

// resolveCustomParamRefs resolves PARAM_REF_* parameter values into structured objects for NEBU_LAUNCH_FILE.
func (d *Daemon) resolveCustomParamRefs(ctx context.Context, params []*v1.Param, values map[string]string) map[string]any {
	out := map[string]any{}
	for _, p := range params {
		raw := strings.TrimSpace(values[p.GetName()])
		if raw == "" {
			continue
		}
		items := []string{raw}
		if p.GetMulti() {
			items = nil
			for part := range strings.SplitSeq(raw, ",") {
				if part = strings.TrimSpace(part); part != "" {
					items = append(items, part)
				}
			}
		}
		resolved := make([]any, 0, len(items))
		for _, item := range items {
			resolved = append(resolved, d.resolveOneRef(ctx, p.GetRef(), item))
		}
		if p.GetMulti() {
			out[p.GetName()] = resolved
		} else if len(resolved) > 0 {
			out[p.GetName()] = resolved[0]
		}
	}
	return out
}

func (d *Daemon) resolveOneRef(ctx context.Context, kind v1.ParamRef, val string) map[string]any {
	info := map[string]any{"value": val, "kind": strings.ToLower(strings.TrimPrefix(kind.String(), "PARAM_REF_"))}
	switch kind {
	case v1.ParamRef_PARAM_REF_ROUTE:
		info["route_base"] = "/v1/routes/" + val
		if d.Pools != nil {
			if r, ok := d.Pools.Route(val); ok {
				info["name"] = r.GetName()
				info["state"] = strings.ToLower(strings.TrimPrefix(r.GetStatus().GetState().String(), "ROUTE_STATE_"))
				info["owner_kind"] = r.GetOwnerKind()
				info["owner_id"] = r.GetOwnerId()
			}
		}
	case v1.ParamRef_PARAM_REF_SLOT:
		if d.Slots != nil {
			if sl, _, err := d.Slots.Get(val); err == nil {
				info["id"] = sl.GetId()
				info["name"] = sl.GetName()
				info["runtime_id"] = sl.GetRuntimeId()
				info["state"] = strings.ToLower(strings.TrimPrefix(sl.GetState().String(), "SLOT_STATE_"))
			}
		}
	case v1.ParamRef_PARAM_REF_MODEL:
		if d.Store != nil {
			if list, err := d.Store.ListManifests(); err == nil {
				for _, m := range list {
					canon := m.GetSourceId() + "/" + m.GetRepo() + "#" + m.GetGroup()
					slash := m.GetSourceId() + "/" + m.GetRepo()
					if m.GetGroup() != "" {
						slash += "/" + m.GetGroup()
					}
					if val == canon || val == "store://"+canon || val == slash || val == m.GetRepo()+"#"+m.GetGroup() || val == m.GetRepo() {
						info["source_id"] = m.GetSourceId()
						info["repo"] = m.GetRepo()
						info["group"] = m.GetGroup()
						info["format_id"] = m.GetFormatId()
						info["path"] = m.GetPath()
						break
					}
				}
			}
		}
	case v1.ParamRef_PARAM_REF_VOICE:
		info["name"] = val
		info["sample_path"] = "/_runtime/control/voices/" + val + "/sample"
	case v1.ParamRef_PARAM_REF_TOOL_SERVER:
		info["name"] = val
	case v1.ParamRef_PARAM_REF_RUNTIME:
		info["id"] = val
	case v1.ParamRef_PARAM_REF_DEVICE:
		if d.Host != nil {
			if prof, err := d.Host.Profile(ctx, false); err == nil {
				for _, dev := range prof.GetDevices() {
					if dev.GetId() == val {
						info["id"] = dev.GetId()
						info["name"] = dev.GetName()
						info["vendor"] = dev.GetVendor()
						break
					}
				}
			}
		}
	}
	return info
}

// onCustomReady registers dynamic HTTP/host/path/L4 exposures in the gateway and bridges
// discovered MCP, OpenAPI, and declarative operations into a live virtual "route:<name>" tool server.
func (d *Daemon) onCustomReady(ctx context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec, ports map[string]int) ([]*v1.CustomExposureStatus, []*v1.CustomOperationInfo, error) {
	var (
		exposures []*v1.CustomExposureStatus
		err       error
	)
	if d.Gateway != nil {
		exposures, err = d.Gateway.RegisterCustom(ctx, rec, spec, ports)
		if err != nil {
			return nil, nil, err
		}
	}
	stateDir := ""
	if d.Custom != nil {
		stateDir = d.Custom.SlotStateDir(cmp.Or(rec.GetSlotId(), rec.GetName(), rec.GetId()))
	}
	rs, ops, derr := tools.DiscoverCustomInterface(ctx, tools.RouteDiscoveryOptions{
		RouteName:  rec.GetName(),
		InstanceID: rec.GetId(),
		Spec:       spec,
		Ports:      ports,
		StateDir:   stateDir,
		SendStdin:  d.Instances.SendStdin,
	})
	if derr != nil && d.Log != nil {
		d.Log.Warn("custom interface discovery failed", "instance", rec.GetName(), "err", derr)
	}
	if old, loaded := d.customTools.LoadAndDelete(rec.GetId()); loaded && d.Tools != nil {
		d.Tools.UnregisterDynamic(old.(string))
	}
	if rs != nil && d.Tools != nil {
		d.Tools.RegisterDynamic(rs.Name(), rs)
		d.customTools.Store(rec.GetId(), rs.Name())
		if d.Log != nil {
			d.Log.Info("custom route tool server registered", "server", rs.Name(), "tools", len(rs.Tools()))
		}
	}
	return exposures, ops, nil
}

// onCustomStop removes dynamic gateway exposures and virtual route tool servers for an instance.
func (d *Daemon) onCustomStop(instanceID string) {
	if d.Gateway != nil {
		d.Gateway.UnregisterCustom(instanceID)
	}
	if v, ok := d.customTools.LoadAndDelete(instanceID); ok && d.Tools != nil {
		name := strings.TrimSpace(v.(string))
		if name != "" {
			d.Tools.UnregisterDynamic(name)
		}
	}
}
