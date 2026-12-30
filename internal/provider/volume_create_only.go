package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Most volume settings only matter when libvirt creates the volume, and
// changing them means replacing it. That needs a state that holds what was
// configured, which is not always so:
//   - Imported volumes have everything libvirt reports in the state, also what
//     nobody configures, such as timestamps.
//   - libvirt changes the owner of a volume when a domain uses it, and does not
//     always change it back. Older versions saved that to the state.
//
// Private state keys mark states that are known to hold the configuration.
// Without the mark, differences that need not come from an edit are only saved
// to the state, instead of deleting a volume nobody wanted to change.
const (
	volumeConfiguredKey   = "configured"
	volumeImportedKey     = "imported"
	volumePermissionsAttr = "permissions"
)

type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// markVolumeConfigured records that the state holds the configuration.
func markVolumeConfigured(ctx context.Context, private privateSetter) diag.Diagnostics {
	return private.SetKey(ctx, volumeConfiguredKey, []byte("true"))
}

func hasMark(ctx context.Context, private privateGetter, key string, diags *diag.Diagnostics) bool {
	value, d := private.GetKey(ctx, key)
	diags.Append(d...)
	return string(value) == "true"
}

// withPriorPermissions returns obj with the permissions of prior, if prior has any.
func withPriorPermissions(ctx context.Context, obj, prior types.Object) (types.Object, diag.Diagnostics) {
	if obj.IsNull() || obj.IsUnknown() || prior.IsNull() || prior.IsUnknown() {
		return obj, nil
	}
	if permissions := prior.Attributes()[volumePermissionsAttr]; permissions.IsNull() || permissions.IsUnknown() {
		return obj, nil
	}
	return replacePermissions(ctx, obj, prior)
}

// replacePermissions returns obj with the permissions of from, even if those are null.
func replacePermissions(ctx context.Context, obj, from types.Object) (types.Object, diag.Diagnostics) {
	if obj.IsNull() || obj.IsUnknown() || from.IsNull() || from.IsUnknown() {
		return obj, nil
	}
	attrs := obj.Attributes()
	attrs[volumePermissionsAttr] = from.Attributes()[volumePermissionsAttr]
	return types.ObjectValue(obj.AttributeTypes(ctx), attrs)
}

const createOnlyDescription = "Changing this replaces the volume."

// ignoreSavedOnly returns the planned object with every difference that does
// not call for a replacement undone. If the result equals the state, the
// volume can stay.
func ignoreSavedOnly(ctx context.Context, name string, plan, state types.Object, configured bool) (types.Object, diag.Diagnostics) {
	if plan.IsNull() && !configured {
		return state, nil
	}
	if plan.IsNull() || plan.IsUnknown() || state.IsNull() || state.IsUnknown() {
		return plan, nil
	}
	before, after := state.Attributes(), plan.Attributes()
	sameClusterSize := !configured && sameSize(before["cluster_size"], before["cluster_size_unit"], after["cluster_size"], after["cluster_size_unit"])
	for attrName, planned := range after {
		var ignore bool
		switch {
		case attrName == volumePermissionsAttr:
			ignore = samePermissions(before[attrName], planned) || !configured && !addsPermissions(before[attrName], planned)
		case name == "target" && attrName == "path":
			// Computed; it gets its value from the state after the plan modifiers of target.
			ignore = planned.IsUnknown()
		case attrName == "cluster_size" || attrName == "cluster_size_unit":
			ignore = sameClusterSize || !configured && planned.IsNull()
		default:
			ignore = !configured && planned.IsNull()
		}
		if ignore {
			after[attrName] = before[attrName]
		}
	}
	return types.ObjectValue(plan.AttributeTypes(ctx), after)
}

func sameSize(before, beforeUnit, after, afterUnit attr.Value) bool {
	x, okX := before.(types.Int64)
	y, okY := after.(types.Int64)
	xUnit, okXUnit := beforeUnit.(types.String)
	yUnit, okYUnit := afterUnit.(types.String)
	if !okX || !okY || !okXUnit || !okYUnit || x.IsNull() || y.IsNull() || y.IsUnknown() || yUnit.IsUnknown() {
		return false
	}
	old, errOld := sizeInBytes(x.ValueInt64(), xUnit.ValueString())
	wanted, errWanted := sizeInBytes(y.ValueInt64(), yUnit.ValueString())
	return errOld == nil && errWanted == nil && old == wanted
}

// replaceIfObjectEdited replaces the volume when target or backing_store changes.
func replaceIfObjectEdited() planmodifier.Object {
	return objectplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
			configured := hasMark(ctx, req.Private, volumeConfiguredKey, &resp.Diagnostics)
			rest, diags := ignoreSavedOnly(ctx, req.Path.String(), req.PlanValue, req.StateValue, configured)
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}
			if !rest.Equal(req.StateValue) {
				resp.RequiresReplace = true
				return
			}
			if configured || req.PlanValue.IsNull() ||
				!setsOtherPermissions(req.StateValue.Attributes()[volumePermissionsAttr], req.PlanValue.Attributes()[volumePermissionsAttr]) {
				return
			}
			resp.Diagnostics.AddAttributeWarning(
				req.Path.AtName(volumePermissionsAttr),
				"Volume permissions are only saved to the state",
				"The permissions in the state were read from the volume and may have been changed by libvirt, "+
					"so they cannot be used to tell whether the configuration was edited. This apply saves the configured "+
					"permissions to the state and does not change the volume. If you did edit them, change the file on "+
					"the host, or recreate the volume with -replace, which deletes its data.",
			)
		}, createOnlyDescription, createOnlyDescription)
}

// replaceIfStringEdited replaces the volume when the setting changes. In a
// state without the mark, a setting that is not configured is no change.
func replaceIfStringEdited() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = !req.PlanValue.IsNull() || hasMark(ctx, req.Private, volumeConfiguredKey, &resp.Diagnostics)
		}, createOnlyDescription, createOnlyDescription)
}

// replaceIfReportedUnitEdited is for the units of values that libvirt reports
// as they are now: without the mark, a difference says nothing.
func replaceIfReportedUnitEdited() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = hasMark(ctx, req.Private, volumeConfiguredKey, &resp.Diagnostics)
		}, createOnlyDescription, createOnlyDescription)
}

// replaceIfAllocationEdited replaces the volume when a configured allocation
// changes. Without the mark the state may hold the space in use, which is not
// the initial allocation.
func replaceIfAllocationEdited() planmodifier.Int64 {
	return int64planmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = !req.ConfigValue.IsNull() && hasMark(ctx, req.Private, volumeConfiguredKey, &resp.Diagnostics)
		}, createOnlyDescription, createOnlyDescription)
}

// replaceIfContentEdited replaces the volume when create changes. libvirt does
// not know where the content of an imported volume came from, so there the
// setting is only saved to the state.
func replaceIfContentEdited() planmodifier.Object {
	return objectplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
			if !contentOnlySaved(ctx, req.StateValue, req.Private, &resp.Diagnostics) {
				resp.RequiresReplace = true
				return
			}
			resp.Diagnostics.AddAttributeWarning(req.Path, "Nothing is uploaded to the imported volume",
				"This apply saves the setting to the state and leaves the content of the volume alone. "+
					"To upload the content, recreate the volume with -replace, which deletes its data.")
		}, createOnlyDescription, createOnlyDescription)
}

func contentOnlySaved(ctx context.Context, state types.Object, private privateGetter, diags *diag.Diagnostics) bool {
	return state.IsNull() && hasMark(ctx, private, volumeImportedKey, diags) && !hasMark(ctx, private, volumeConfiguredKey, diags)
}

// setsOtherPermissions reports whether a permission is configured and differs from the state.
func setsOtherPermissions(state, plan attr.Value) bool {
	before, after, ok := knownObjects(state, plan)
	if !ok {
		return false
	}
	for name, value := range after {
		if !value.IsNull() && !value.Equal(before[name]) && !samePermissions(state, plan) {
			return true
		}
	}
	return false
}

// samePermissions compares permissions, treating modes like 770 and 0770 as equal.
func samePermissions(a, b attr.Value) bool {
	if a.Equal(b) {
		return true
	}
	before, after, ok := knownObjects(a, b)
	if !ok {
		return false
	}
	for name, value := range after {
		if value.Equal(before[name]) {
			continue
		}
		x, okX := before[name].(types.String)
		y, okY := value.(types.String)
		if name != "mode" || !okX || !okY || x.IsNull() || y.IsNull() || y.IsUnknown() ||
			canonicalOctalMode(x.ValueString()) != canonicalOctalMode(y.ValueString()) {
			return false
		}
	}
	return true
}

// addsPermissions reports whether after sets a permission that before does not
// have. Reading a volume never drops one, so this is always an edit.
func addsPermissions(a, b attr.Value) bool {
	if a.IsNull() {
		return !b.IsNull()
	}
	before, after, ok := knownObjects(a, b)
	if !ok {
		return false
	}
	for name, value := range after {
		if before[name].IsNull() && !value.IsNull() {
			return true
		}
	}
	return false
}

func knownObjects(a, b attr.Value) (map[string]attr.Value, map[string]attr.Value, bool) {
	x, okX := a.(types.Object)
	y, okY := b.(types.Object)
	if !okX || !okY || x.IsNull() || x.IsUnknown() || y.IsNull() || y.IsUnknown() {
		return nil, nil, false
	}
	return x.Attributes(), y.Attributes(), true
}
