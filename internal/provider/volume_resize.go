package provider

import (
	"context"
	"fmt"
	"math"
	"strings"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"libvirt.org/go/libvirtxml"
)

// sizeInBytes converts a size the way libvirt does (virScaleInteger): units
// are case-insensitive, KiB and K are 1024 bytes, KB is 1000, none is bytes.
func sizeInBytes(value int64, unit string) (uint64, error) {
	if value < 0 {
		return 0, fmt.Errorf("size %d is negative", value)
	}
	u := strings.ToLower(unit)
	scale := uint64(1)
	switch u {
	case "", "b", "byte", "bytes":
	default:
		base := uint64(1024)
		switch u[1:] {
		case "", "ib":
		case "b":
			base = 1000
		default:
			return 0, fmt.Errorf("unknown unit %q", unit)
		}
		power := strings.IndexByte("kmgtpe", u[0])
		if power < 0 {
			return 0, fmt.Errorf("unknown unit %q", unit)
		}
		for range power + 1 {
			scale *= base
		}
	}
	if uint64(value) > math.MaxInt64/scale {
		return 0, fmt.Errorf("size %d %s is too large", value, unit)
	}
	return uint64(value) * scale, nil
}

func capacityInBytes(capacity types.Int64, unit types.String) (uint64, error) {
	return sizeInBytes(capacity.ValueInt64(), unit.ValueString())
}

const capacityChangeDescription = "A larger capacity grows the volume, a smaller one replaces it."

// volumeShrinks reports whether the plan asks for a smaller volume than the
// one in the state. A capacity that is not known yet does not count: if it
// turns out to be smaller, the update fails and the volume is kept.
func volumeShrinks(ctx context.Context, state tfsdk.State, plan tfsdk.Plan) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	var before, after types.Int64
	var beforeUnit, afterUnit types.String
	diags.Append(state.GetAttribute(ctx, path.Root("capacity"), &before)...)
	diags.Append(state.GetAttribute(ctx, path.Root("capacity_unit"), &beforeUnit)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("capacity"), &after)...)
	diags.Append(plan.GetAttribute(ctx, path.Root("capacity_unit"), &afterUnit)...)
	if diags.HasError() || before.IsNull() || after.IsNull() || after.IsUnknown() || afterUnit.IsUnknown() {
		return false, diags
	}
	old, err := capacityInBytes(before, beforeUnit)
	if err != nil {
		diags.AddAttributeError(path.Root("capacity"), "Invalid Capacity In State", err.Error())
		return false, diags
	}
	wanted, err := capacityInBytes(after, afterUnit)
	if err != nil {
		diags.AddAttributeError(path.Root("capacity"), "Invalid Capacity", err.Error())
		return false, diags
	}
	return wanted < old, diags
}

func replaceIfCapacityShrinks() planmodifier.Int64 {
	return int64planmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace, resp.Diagnostics = volumeShrinks(ctx, req.State, req.Plan)
		}, capacityChangeDescription, capacityChangeDescription)
}

func replaceIfCapacityUnitShrinks() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(
		func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace, resp.Diagnostics = volumeShrinks(ctx, req.State, req.Plan)
		}, capacityChangeDescription, capacityChangeDescription)
}

// updateCapacity grows the volume of the model and reads the new sizes into it.
func (r *VolumeResource) updateCapacity(ctx context.Context, model *VolumeResourceModel, wanted uint64, diags *diag.Diagnostics) {
	volume, err := r.client.Libvirt().StorageVolLookupByKey(model.Key.ValueString())
	if err != nil {
		diags.AddError("Volume Not Found", fmt.Sprintf("Storage volume not found: %s", err))
		return
	}
	if err := r.growVolume(volume, wanted); err != nil {
		diags.AddAttributeError(path.Root("capacity"), "Volume Not Resized", err.Error())
		return
	}

	planModel := model.StorageVolumeModel
	diags.Append(r.readVolume(ctx, model, volume, &planModel)...)
	if diags.HasError() {
		return
	}
	// The file may have another owner by now; keep the configured settings.
	var d diag.Diagnostics
	model.Target, d = withConfigured(ctx, model.Target, planModel.Target)
	diags.Append(d...)
	model.BackingStore, d = withConfigured(ctx, model.BackingStore, planModel.BackingStore)
	diags.Append(d...)
}

// growVolume makes the volume at least as large as wanted. It never shrinks it.
func (r *VolumeResource) growVolume(volume golibvirt.StorageVol, wanted uint64) error {
	_, current, _, err := r.client.Libvirt().StorageVolGetInfo(volume)
	if err != nil {
		return fmt.Errorf("could not read the size of the volume: %w", err)
	}
	if current == wanted {
		return nil // already grown outside Terraform
	}
	if current > wanted {
		return fmt.Errorf("the volume has %d bytes, which is more than the configured %d. "+
			"Shrinking would lose data; set capacity to the real size, or larger", current, wanted)
	}

	// libvirt does not check this. qcow2 files are locked by QEMU, but a raw
	// volume would grow without the domain noticing.
	domain, err := r.activeDomainUsing(volume)
	if err != nil {
		return err
	}
	if domain != "" {
		return fmt.Errorf("domain %q is running and uses the volume. Shut it down and apply again", domain)
	}

	if err := r.client.Libvirt().StorageVolResize(volume, wanted, 0); err != nil {
		return fmt.Errorf("could not grow the volume from %d to %d bytes: %w", current, wanted, err)
	}
	return nil
}

// activeDomainUsing returns the name of an active domain with the volume as a disk, or "".
func (r *VolumeResource) activeDomainUsing(volume golibvirt.StorageVol) (string, error) {
	volumePath, err := r.client.Libvirt().StorageVolGetPath(volume)
	if err != nil {
		return "", fmt.Errorf("could not read the path of the volume: %w", err)
	}
	domains, _, err := r.client.Libvirt().ConnectListAllDomains(1, golibvirt.ConnectListDomainsActive)
	if err != nil {
		return "", fmt.Errorf("could not list the running domains: %w", err)
	}
	for _, domain := range domains {
		xmlDoc, err := r.client.Libvirt().DomainGetXMLDesc(domain, 0)
		if err != nil {
			if golibvirt.IsNotFound(err) {
				continue // stopped since it was listed
			}
			return "", fmt.Errorf("could not check whether domain %q uses the volume: %w", domain.Name, err)
		}
		var def libvirtxml.Domain
		if err := def.Unmarshal(xmlDoc); err != nil {
			return "", fmt.Errorf("could not check whether domain %q uses the volume: %w", domain.Name, err)
		}
		if domainUsesVolume(&def, volume.Pool, volume.Name, volumePath) {
			return domain.Name, nil
		}
	}
	return "", nil
}

// domainUsesVolume looks at the disks of the domain, their backing files and
// copy targets, and at file systems.
func domainUsesVolume(def *libvirtxml.Domain, pool, name, volumePath string) bool {
	if def.Devices == nil {
		return false
	}
	matches := func(source *libvirtxml.DomainDiskSource) bool {
		return source != nil &&
			(source.File != nil && source.File.File == volumePath ||
				source.Block != nil && source.Block.Dev == volumePath ||
				source.Volume != nil && source.Volume.Pool == pool && source.Volume.Volume == name)
	}
	for _, disk := range def.Devices.Disks {
		if matches(disk.Source) || disk.Mirror != nil && matches(disk.Mirror.Source) {
			return true
		}
		for backing := disk.BackingStore; backing != nil; backing = backing.BackingStore {
			if matches(backing.Source) {
				return true
			}
		}
	}
	for _, fs := range def.Devices.Filesystems {
		if source := fs.Source; source != nil &&
			(source.File != nil && source.File.File == volumePath ||
				source.Block != nil && source.Block.Dev == volumePath ||
				source.Volume != nil && source.Volume.Pool == pool && source.Volume.Volume == name) {
			return true
		}
	}
	return false
}
