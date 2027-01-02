package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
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

// capacityInUnit converts a size in bytes to the unit.
func capacityInUnit(size uint64, unit types.String) (types.Int64, error) {
	scale, err := sizeInBytes(1, unit.ValueString())
	if err != nil {
		return types.Int64Null(), err
	}
	if size%scale != 0 {
		return types.Int64Null(), fmt.Errorf("the volume has %d bytes, which cannot be written in %q. "+
			"Set capacity too, or remove capacity_unit", size, unit.ValueString())
	}
	return types.Int64Value(int64(size / scale)), nil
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
	model.Target, d = withConfiguredTarget(ctx, model.Target, planModel.Target)
	diags.Append(d...)
	model.BackingStore = planModel.BackingStore
}

// growVolume makes the volume at least as large as wanted. It never shrinks
// it. A volume that is the disk of a running domain is grown through the
// domain, so that the guest sees the new size.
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

	// libvirt does not check for running domains. qcow2 files are locked by
	// QEMU, but a raw volume would grow without the domain noticing.
	users, err := r.activeDomainsUsing(volume)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return r.growLiveVolume(users, current, wanted)
	}

	if err := r.client.Libvirt().StorageVolResize(volume, wanted, 0); err != nil {
		return fmt.Errorf("could not grow the volume from %d to %d bytes: %w", current, wanted, err)
	}
	return nil
}

// growLiveVolume grows a volume through the running domain that has it as a
// disk, so that QEMU resizes the image and tells the guest.
func (r *VolumeResource) growLiveVolume(users []volumeUser, current, wanted uint64) error {
	if len(users) > 1 {
		return fmt.Errorf("domains %q and %q are running and both use the volume. "+
			"Shut them down and apply again", users[0].domain.Name, users[1].domain.Name)
	}
	user := users[0]
	if user.disk == "" {
		return fmt.Errorf("domain %q is running and uses the volume, but not as a single writable disk, "+
			"so it cannot be resized live. Shut it down and apply again", user.domain.Name)
	}
	err := r.client.Libvirt().DomainBlockResize(user.domain, user.disk, wanted, golibvirt.DomainBlockResizeBytes)
	if err != nil {
		return fmt.Errorf("could not grow disk %q of the running domain %q from %d to %d bytes: %w",
			user.disk, user.domain.Name, current, wanted, err)
	}
	return nil
}

// fitUploadedVolume grows a new volume to the wanted size after an upload: an
// image like qcow2 brings its own size. created is the size before the upload.
func (r *VolumeResource) fitUploadedVolume(volume golibvirt.StorageVol, created, wanted uint64) error {
	_, current, _, err := r.client.Libvirt().StorageVolGetInfo(volume)
	if err != nil {
		return fmt.Errorf("could not read the size of the volume after the upload: %w", err)
	}
	grow, err := uploadNeedsGrowing(created, current, wanted)
	if err != nil || !grow {
		return err
	}
	if err := r.client.Libvirt().StorageVolResize(volume, wanted, 0); err != nil {
		return fmt.Errorf("could not grow the uploaded image from %d to %d bytes: %w", current, wanted, err)
	}
	return nil
}

// uploadNeedsGrowing compares the size of a volume after an upload with the
// wanted one. A volume that was already larger before the upload is fine: LVM
// rounds sizes up. It also cannot resize, so do not ask for it needlessly.
func uploadNeedsGrowing(created, current, wanted uint64) (bool, error) {
	if current > max(created, wanted) {
		return false, fmt.Errorf("the uploaded image has a size of %d bytes, which is more than the configured %d. "+
			"Set capacity to at least the size of the image, or remove it", current, wanted)
	}
	return current < wanted, nil
}

// refreshPool makes libvirt look at the files of the pool again. libvirt
// answers with an internal error while another volume is being created in the
// pool, so wait for that. If the refresh itself fails, libvirt stops the pool
// and the next try gets another error.
func (r *VolumeResource) refreshPool(ctx context.Context, pool golibvirt.StoragePool) error {
	var busy error
	for {
		err := r.client.Libvirt().StoragePoolRefresh(pool, 0)
		if err == nil {
			return nil
		}
		var libvirtErr golibvirt.Error
		if !errors.As(err, &libvirtErr) || libvirtErr.Code != uint32(golibvirt.ErrInternalError) {
			return fmt.Errorf("could not refresh the storage pool after the upload: %w", errors.Join(err, busy))
		}
		if busy == nil {
			tflog.Info(ctx, "Storage pool is busy, waiting to refresh it", map[string]any{"pool": pool.Name, "error": err.Error()})
		}
		busy = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("could not refresh the storage pool after the upload: %w", errors.Join(ctx.Err(), busy))
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// poolStoresFiles reports whether the volumes of the pool are plain files. In
// other pools, like LVM, a smaller allocation makes another kind of volume.
func (r *VolumeResource) poolStoresFiles(pool golibvirt.StoragePool) (bool, error) {
	xmlDoc, err := r.client.Libvirt().StoragePoolGetXMLDesc(pool, 0)
	if err != nil {
		return false, fmt.Errorf("could not read the type of the storage pool: %w", err)
	}
	var def libvirtxml.StoragePool
	if err := def.Unmarshal(xmlDoc); err != nil {
		return false, fmt.Errorf("could not read the type of the storage pool: %w", err)
	}
	switch def.Type {
	case "dir", "fs", "netfs", "vstorage":
		return true, nil
	}
	return false, nil
}

// volumeFormat returns the configured target.format.type, or "".
func volumeFormat(target types.Object) string {
	if target.IsNull() || target.IsUnknown() {
		return ""
	}
	format, ok := target.Attributes()["format"].(types.Object)
	if !ok || format.IsNull() || format.IsUnknown() {
		return ""
	}
	if value, ok := format.Attributes()["type"].(types.String); ok {
		return value.ValueString()
	}
	return ""
}

// volumeUser is an active domain that uses a volume. disk is the target of the
// disk to resize, or "" if the volume cannot be resized through the domain.
type volumeUser struct {
	domain golibvirt.Domain
	disk   string
}

// activeDomainUsing returns the name of an active domain that uses the volume, or "".
func (r *VolumeResource) activeDomainUsing(volume golibvirt.StorageVol) (string, error) {
	users, err := r.activeDomainsUsing(volume)
	if err != nil || len(users) == 0 {
		return "", err
	}
	return users[0].domain.Name, nil
}

// activeDomainsUsing returns the active domains that use the volume.
func (r *VolumeResource) activeDomainsUsing(volume golibvirt.StorageVol) ([]volumeUser, error) {
	volumePath, err := r.client.Libvirt().StorageVolGetPath(volume)
	if err != nil {
		return nil, fmt.Errorf("could not read the path of the volume: %w", err)
	}
	domains, _, err := r.client.Libvirt().ConnectListAllDomains(1, golibvirt.ConnectListDomainsActive)
	if err != nil {
		return nil, fmt.Errorf("could not list the running domains: %w", err)
	}
	var users []volumeUser
	for _, domain := range domains {
		xmlDoc, err := r.client.Libvirt().DomainGetXMLDesc(domain, 0)
		if err != nil {
			if golibvirt.IsNotFound(err) {
				continue // stopped since it was listed
			}
			return nil, fmt.Errorf("could not check whether domain %q uses the volume: %w", domain.Name, err)
		}
		var def libvirtxml.Domain
		if err := def.Unmarshal(xmlDoc); err != nil {
			return nil, fmt.Errorf("could not check whether domain %q uses the volume: %w", domain.Name, err)
		}
		disks, other := volumeUses(&def, volume.Pool, volume.Name, volumePath)
		if len(disks) == 0 && !other {
			continue
		}
		user := volumeUser{domain: domain}
		if len(disks) == 1 && !other {
			user.disk = disks[0]
		}
		users = append(users, user)
	}
	return users, nil
}

// domainUsesVolume reports whether the domain uses the volume in any way.
func domainUsesVolume(def *libvirtxml.Domain, pool, name, volumePath string) bool {
	disks, other := volumeUses(def, pool, name, volumePath)
	return len(disks) > 0 || other
}

// volumeUses looks at the disks of the domain, their backing files and copy
// targets, and at file systems. disks has the targets of the disks with the
// volume as their own writable image, which can be resized while the domain
// runs. other reports any other use.
func volumeUses(def *libvirtxml.Domain, pool, name, volumePath string) (disks []string, other bool) {
	if def.Devices == nil {
		return nil, false
	}
	matches := func(source *libvirtxml.DomainDiskSource) bool {
		return source != nil &&
			(source.File != nil && source.File.File == volumePath ||
				source.Block != nil && source.Block.Dev == volumePath ||
				source.Volume != nil && source.Volume.Pool == pool && source.Volume.Volume == name)
	}
	for _, disk := range def.Devices.Disks {
		if matches(disk.Source) {
			if disk.Target != nil && disk.Target.Dev != "" &&
				disk.ReadOnly == nil && disk.Transient == nil && disk.Mirror == nil {
				disks = append(disks, disk.Target.Dev)
			} else {
				other = true
			}
		}
		if disk.Mirror != nil && matches(disk.Mirror.Source) {
			other = true
		}
		for backing := disk.BackingStore; backing != nil; backing = backing.BackingStore {
			if matches(backing.Source) {
				other = true
			}
		}
	}
	for _, fs := range def.Devices.Filesystems {
		if source := fs.Source; source != nil &&
			(source.File != nil && source.File.File == volumePath ||
				source.Block != nil && source.Block.Dev == volumePath ||
				source.Volume != nil && source.Volume.Pool == pool && source.Volume.Volume == name) {
			other = true
		}
	}
	return disks, other
}
