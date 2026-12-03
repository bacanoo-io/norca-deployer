// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// The kinds whose files are in the format of a command of Norca (design
// §4.1): Rigger decodes a quota with the parser of norca quota init and an
// external service with the one of norca service apply, so the importer
// writes them so, not as the fields of their API types.

// apiResources are the resources of a quota as the API writes them.
type apiResources struct {
	CPU, Cores, MemoryMB, MemoryMaxMB, DiskMB int
	Networks, Devices                         []any
}

// apiQuota is a quota as the API writes it.
type apiQuota struct {
	Name, Description, Enforce string
	Limits                     []struct {
		Region                      string
		RegionLimit                 *apiResources
		VariablesLimit, Allocations *int
	}
	TaskDefaults, TaskMax *apiResources
}

// renderQuota writes a quota in the file format of norca quota init: a
// limit block per region with its region_limit (cpu, memory, memory_max),
// variables_limit and allocations; task_defaults (cpu, memory,
// memory_max); task_max (cpu, cores, memory, memory_max); enforce. A
// quota with what that format can't hold is refused with the reason, so
// that it is left for the person, not written without it.
func renderQuota(q *apiQuota) ([]byte, error) {
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("quota", []string{q.Name}).Body()

	setString(body, "description", q.Description)
	setString(body, "enforce", q.Enforce)

	for _, l := range q.Limits {
		lb := body.AppendNewBlock("limit", nil).Body()
		setString(lb, "region", l.Region)
		setIntPtr(lb, "variables_limit", l.VariablesLimit)
		setIntPtr(lb, "allocations", l.Allocations)

		if r := l.RegionLimit; r != nil {
			if r.Cores != 0 || r.DiskMB != 0 || len(r.Networks) > 0 || len(r.Devices) > 0 {
				return nil, fmt.Errorf("its region limit has cores, disk, networks or devices, which the file of norca quota init can't hold")
			}

			writeResources(lb.AppendNewBlock("region_limit", nil).Body(), r)
		}
	}

	for _, block := range []struct {
		name  string
		r     *apiResources
		cores bool
	}{{"task_defaults", q.TaskDefaults, false}, {"task_max", q.TaskMax, true}} {
		r := block.r
		if r == nil || r.CPU == 0 && r.Cores == 0 && r.MemoryMB == 0 && r.MemoryMaxMB == 0 && r.DiskMB == 0 &&
			len(r.Networks) == 0 && len(r.Devices) == 0 {
			continue
		}

		if (!block.cores && r.Cores != 0) || r.DiskMB != 0 || len(r.Networks) > 0 || len(r.Devices) > 0 {
			return nil, fmt.Errorf("its %s has resources the file of norca quota init can't hold", block.name)
		}

		writeResources(body.AppendNewBlock(block.name, nil).Body(), r)
	}

	return hclwrite.Format(f.Bytes()), nil
}

// writeResources writes the resources of a quota block that are set.
func writeResources(b *hclwrite.Body, r *apiResources) {
	for _, a := range []struct {
		name string
		v    int
	}{{"cpu", r.CPU}, {"cores", r.Cores}, {"memory", r.MemoryMB}, {"memory_max", r.MemoryMaxMB}} {
		if a.v != 0 {
			b.SetAttributeValue(a.name, cty.NumberIntVal(int64(a.v)))
		}
	}
}

// apiCheck is a check of an external service as the API writes it: its
// durations in nanoseconds.
type apiCheck struct {
	ID, Name, Type, Notes, HTTP, Method, Body, TLSServerName, TCP, InitialStatus string
	Header                                                                       map[string][]string
	TLSSkipVerify                                                                bool
	TTL, Interval, Timeout                                                       int64
}

// renderExternal writes an external service in the file format of norca
// service apply, without the namespace (the directory's): external
// "<name>" { id, address, port, tags, meta, datacenter,
// deregister_critical_after, check { ... }, checked_by { ... } }.
func renderExternal(reg *externalRegistration) ([]byte, error) {
	ext := reg.External
	f := hclwrite.NewEmptyFile()
	body := f.Body().AppendNewBlock("external", []string{reg.ServiceName}).Body()

	if ext.LocalID != "" && ext.LocalID != reg.ServiceName {
		setString(body, "id", ext.LocalID)
	}

	setString(body, "address", reg.Address)

	if reg.Port != 0 {
		body.SetAttributeValue("port", cty.NumberIntVal(int64(reg.Port)))
	}

	if len(reg.Tags) > 0 {
		body.SetAttributeValue("tags", stringList(reg.Tags))
	}

	if len(reg.Meta) > 0 {
		body.SetAttributeValue("meta", stringMap(reg.Meta))
	}

	setString(body, "datacenter", reg.Datacenter)
	setDuration(body, "deregister_critical_after", ext.DeregisterCriticalAfter)

	for _, c := range ext.Checks {
		cb := body.AppendNewBlock("check", nil).Body()
		for _, a := range []struct{ name, v string }{
			{"id", c.ID}, {"name", c.Name}, {"type", c.Type}, {"notes", c.Notes}, {"http", c.HTTP}, {"method", c.Method},
			{"body", c.Body}, {"tls_server_name", c.TLSServerName}, {"tcp", c.TCP}, {"initial_status", c.InitialStatus},
		} {
			setString(cb, a.name, a.v)
		}

		if len(c.Header) > 0 {
			header := map[string]cty.Value{}
			for k, vs := range c.Header {
				header[k] = stringList(vs)
			}
			cb.SetAttributeValue("header", cty.ObjectVal(header))
		}

		if c.TLSSkipVerify {
			cb.SetAttributeValue("tls_skip_verify", cty.True)
		}

		setDuration(cb, "ttl", c.TTL)
		setDuration(cb, "interval", c.Interval)
		setDuration(cb, "timeout", c.Timeout)
	}

	if by := ext.CheckedBy; by != nil && (by.NodePool != "" || len(by.Datacenters) > 0) {
		cb := body.AppendNewBlock("checked_by", nil).Body()
		setString(cb, "node_pool", by.NodePool)

		if len(by.Datacenters) > 0 {
			cb.SetAttributeValue("datacenters", stringList(by.Datacenters))
		}
	}

	return hclwrite.Format(f.Bytes()), nil
}

func setString(b *hclwrite.Body, name, v string) {
	if v != "" {
		b.SetAttributeValue(name, cty.StringVal(v))
	}
}

func setIntPtr(b *hclwrite.Body, name string, v *int) {
	if v != nil {
		b.SetAttributeValue(name, cty.NumberIntVal(int64(*v)))
	}
}

// setDuration writes a duration of the API, in nanoseconds, as Go writes
// it ("1m0s"), which the files of Norca read.
func setDuration(b *hclwrite.Body, name string, ns int64) {
	if ns != 0 {
		b.SetAttributeValue(name, cty.StringVal(time.Duration(ns).String()))
	}
}

// stringList is a list of strings; cty.ListVal refuses an empty one.
func stringList(v []string) cty.Value {
	if len(v) == 0 {
		return cty.ListValEmpty(cty.String)
	}

	vals := make([]cty.Value, len(v))
	for i, s := range v {
		vals[i] = cty.StringVal(s)
	}

	return cty.ListVal(vals)
}

// stringMap is a map of strings as an object, its keys sorted.
func stringMap(m map[string]string) cty.Value {
	obj := make(map[string]cty.Value, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		obj[k] = cty.StringVal(m[k])
	}

	return cty.ObjectVal(obj)
}
