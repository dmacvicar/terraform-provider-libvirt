package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// libvirt uses a volume's permissions only when it creates the file. Later it
// changes the owner itself when a domain uses the volume, and it does not
// always change it back (backing files stay with the QEMU user). The state
// therefore keeps the configured permissions, not the current ones.
//
// States written by older versions, and imported volumes, hold the
// permissions the file had at that moment. This private state key marks
// states whose permissions are known to come from the configuration.
const (
	volumePermissionsConfiguredKey = "permissions_configured"
	volumePermissionsAttr          = "permissions"
)

type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

func markVolumePermissionsConfigured(ctx context.Context, private privateSetter) diag.Diagnostics {
	return private.SetKey(ctx, volumePermissionsConfiguredKey, []byte("true"))
}

func volumePermissionsConfigured(ctx context.Context, private privateGetter) (bool, diag.Diagnostics) {
	value, diags := private.GetKey(ctx, volumePermissionsConfiguredKey)
	return string(value) == "true", diags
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

// replaceUnlessOnlyPermissionsDrifted replaces the volume on any change to the
// object, except when only permissions differ and the state may hold values
// that were read from the file. Replacing would then destroy a volume nobody
// edited, so the configured permissions are only saved to the state.
func replaceUnlessOnlyPermissionsDrifted() planmodifier.Object {
	description := "Changing this replaces the volume."
	return objectplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
			if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
				resp.RequiresReplace = true
				return
			}
			state, plan := req.StateValue.Attributes(), req.PlanValue.Attributes()
			for name, planned := range plan {
				if name == volumePermissionsAttr || planned.Equal(state[name]) {
					continue
				}
				// target.path is computed and gets its value from the state
				// after this modifier has run.
				if name == "path" && planned.IsUnknown() && req.Path.String() == "target" {
					continue
				}
				resp.RequiresReplace = true
				return
			}

			before, after := state[volumePermissionsAttr], plan[volumePermissionsAttr]
			if samePermissions(before, after) {
				return
			}
			configured, diags := volumePermissionsConfigured(ctx, req.Private)
			resp.Diagnostics.Append(diags...)
			if configured || addsPermissions(before, after) {
				resp.RequiresReplace = true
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
		},
		description, description,
	)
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
