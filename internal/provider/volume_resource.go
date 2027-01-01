package provider

import (
	"context"
	"fmt"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/dmacvicar/terraform-provider-libvirt/v2/internal/generated"
	"github.com/dmacvicar/terraform-provider-libvirt/v2/internal/libvirt"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"libvirt.org/go/libvirtxml"
)

// Ensure the implementation satisfies the resource.Resource interface
var _ resource.Resource = &VolumeResource{}
var _ resource.ResourceWithImportState = &VolumeResource{}

const volumeDescription = "Manages a storage volume in a libvirt storage pool.\n\n" +
	"A larger `capacity` grows the volume and keeps its data, if the pool type supports it (directory and file system " +
	"pools do, LVM pools do not). Changing any other setting, or making the volume smaller, replaces it: " +
	"**the old volume and its data are deleted**. The plan then says `must be replaced`.\n\n" +
	"Settings in `target` and `backing_store` are used when the volume is created. If the volume is changed outside " +
	"Terraform later, the plan does not show it.\n\n" +
	"Imported volumes, and volumes created with provider version 0.9.9 or older, may have values in the state that were " +
	"read from the volume. On the first change, removed settings and differences in `allocation` or existing `permissions` " +
	"are therefore only saved to the state. For imported volumes this includes adding `create`; in all other cases changing or removing `create` replaces the volume. All other settings that differ " +
	"from the volume, for example the format or `cluster_size`, still replace it. Check the plan before applying."

const volumePermissionsNote = "libvirt changes the owner when a domain uses the volume; such changes are ignored. " +
	"Changing this setting replaces the volume and deletes its data. On imported volumes, and volumes created with provider " +
	"version 0.9.9 or older, the first change of an existing permission is only saved to the state, with a warning; " +
	"adding an owner, group or mode replaces the volume."

// VolumeResource defines the resource implementation
type VolumeResource struct {
	client *libvirt.Client
}

// VolumeResourceModel extends generated model with resource-specific fields
type VolumeResourceModel struct {
	generated.StorageVolumeModel
	ID     types.String `tfsdk:"id"`     // Resource-specific ID
	Pool   types.String `tfsdk:"pool"`   // Provider-specific: which pool to create in
	Path   types.String `tfsdk:"path"`   // Computed: convenience field mirroring target.path
	Create types.Object `tfsdk:"create"` // Provider-specific: upload content on create
}

// VolumeCreateModel describes the create block for volume initialization
type VolumeCreateModel struct {
	Content types.Object `tfsdk:"content"`
}

// VolumeCreateContentModel describes the content block for uploading from URL
type VolumeCreateContentModel struct {
	URL types.String `tfsdk:"url"`
}

// NewVolumeResource creates a new volume resource
func NewVolumeResource() resource.Resource {
	return &VolumeResource{}
}

// Metadata returns the resource type name
func (r *VolumeResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

// Schema defines the resource schema
func (r *VolumeResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	// Get base target schema from generated code
	baseTargetAttr := mustSingleNestedAttribute(generated.StorageVolumeTargetSchemaAttribute(), "StorageVolumeTarget")

	// Override path to be Computed
	targetAttrs := baseTargetAttr.Attributes
	targetAttrs["path"] = schema.StringAttribute{
		Description: "Volume path on the host filesystem",
		Computed:    true,
		PlanModifiers: []planmodifier.String{
			stringplanmodifier.UseStateForUnknown(),
		},
	}

	// Normalize permissions.mode to avoid diffs (e.g., 770 vs 0770)
	permissionsAttr := mustSingleNestedAttribute(targetAttrs["permissions"], "StorageVolumeTargetPermissions")
	permissionsAttrs := permissionsAttr.Attributes
	modeAttr := mustStringAttribute(permissionsAttrs["mode"], "StorageVolumeTargetPermissions.mode")
	modeAttr.PlanModifiers = append(modeAttr.PlanModifiers, OctalModePlanModifier())
	permissionsAttrs["mode"] = modeAttr
	permissionsAttr.Attributes = permissionsAttrs
	permissionsAttr.Description = "Ownership, mode and SELinux label that libvirt gives the volume when it creates it. " + volumePermissionsNote
	permissionsAttr.MarkdownDescription = permissionsAttr.Description
	targetAttrs["permissions"] = permissionsAttr

	// backing_store is create-only too: libvirt cannot change the backing file
	// of an existing volume, and the Update stub rejects every change.
	backingStoreAttr := mustSingleNestedAttribute(generated.StorageVolumeBackingStoreSchemaAttribute(), "StorageVolumeBackingStore")
	backingStoreAttr.PlanModifiers = append(backingStoreAttr.PlanModifiers, replaceIfObjectEdited())

	// Use generated schema with provider-specific overrides
	resp.Schema = generated.StorageVolumeSchema(map[string]schema.Attribute{
		"id": schema.StringAttribute{
			Description: "Volume identifier (same as key)",
			Computed:    true,
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"pool": schema.StringAttribute{
			Description: "Name of the storage pool where the volume will be created",
			Required:    true,
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.RequiresReplace(),
			},
		},
		"path": schema.StringAttribute{
			Description: "Volume path on the host filesystem (same as target.path)",
			Computed:    true,
			PlanModifiers: []planmodifier.String{
				stringplanmodifier.UseStateForUnknown(),
			},
		},
		"capacity": schema.Int64Attribute{
			Description: "Volume capacity, in bytes unless capacity_unit is set (required unless using create.content). " +
				"With create.content the image is grown to this size; if the image is larger, the apply fails. " +
				"A larger value grows the volume and keeps its data; domains using it must be shut down, and partitions and " +
				"filesystems inside it are not changed. A smaller value replaces the volume and deletes its data.",
			Optional: true,
			Computed: true,
			PlanModifiers: []planmodifier.Int64{
				replaceIfCapacityShrinks(),
			},
		},
		"allocation": schema.Int64Attribute{
			Description: "Initial volume allocation in bytes. Omit to use libvirt's default full allocation; set below capacity to request sparse allocation where supported. An uploaded qcow2 image without target.format reserves no space by default in pools that store files.",
			Optional:    true,
			Computed:    true,
			PlanModifiers: []planmodifier.Int64{
				replaceIfAllocationEdited(),
			},
		},
		"target": schema.SingleNestedAttribute{
			Description: "Volume target device and format. Changing it requires replacement.",
			Optional:    true,
			Attributes:  targetAttrs,
			PlanModifiers: []planmodifier.Object{
				replaceIfObjectEdited(),
			},
		},
		"backing_store": backingStoreAttr,
		"create": schema.SingleNestedAttribute{
			Description: "Volume creation options for initializing volume content from external sources",
			Optional:    true,
			Attributes: map[string]schema.Attribute{
				"content": schema.SingleNestedAttribute{
					Description: "Upload content from a URL or local file",
					Required:    true,
					Attributes: map[string]schema.Attribute{
						"url": schema.StringAttribute{
							Description: "URL to download content from",
							Required:    true,
						},
					},
				},
			},
			PlanModifiers: []planmodifier.Object{
				replaceIfContentEdited(),
			},
		},
	})

	// The remaining settings from the generated schema are create-only as well.
	for name, modifier := range map[string]planmodifier.String{
		"type":            replaceIfStringEdited(),
		"allocation_unit": replaceIfReportedUnitEdited(),
		"physical_unit":   replaceIfReportedUnitEdited(),
	} {
		a := mustStringAttribute(resp.Schema.Attributes[name], "StorageVolume."+name)
		a.PlanModifiers = append(a.PlanModifiers, modifier)
		resp.Schema.Attributes[name] = a
	}
	resp.Schema.MarkdownDescription = volumeDescription
	capacityUnit := mustStringAttribute(resp.Schema.Attributes["capacity_unit"], "StorageVolume.capacity_unit")
	capacityUnit.PlanModifiers = append(capacityUnit.PlanModifiers, replaceIfCapacityUnitShrinks())
	resp.Schema.Attributes["capacity_unit"] = capacityUnit
}

// Configure configures the resource
func (r *VolumeResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	client, ok := req.ProviderData.(*libvirt.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *libvirt.Client, got: %T", req.ProviderData),
		)
		return
	}

	r.client = client
}

// Create creates a new storage volume
func (r *VolumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var model VolumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	volumeName := model.Name.ValueString()
	poolName := model.Pool.ValueString()

	tflog.Debug(ctx, "Creating storage volume", map[string]any{
		"name": volumeName,
		"pool": poolName,
	})

	// Look up the pool
	pool, err := r.client.Libvirt().StoragePoolLookupByName(poolName)
	if err != nil {
		resp.Diagnostics.AddError(
			"Pool Not Found",
			fmt.Sprintf("Storage pool '%s' not found: %s", poolName, err),
		)
		return
	}

	// Check if we're uploading content from a URL
	var uploadStream *URLStream
	var uploadCapacity *int64

	if !model.Create.IsNull() && !model.Create.IsUnknown() {
		var createModel VolumeCreateModel
		diags := model.Create.As(ctx, &createModel, basetypes.ObjectAsOptions{})
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}

		if !createModel.Content.IsNull() && !createModel.Content.IsUnknown() {
			var contentModel VolumeCreateContentModel
			diags := createModel.Content.As(ctx, &contentModel, basetypes.ObjectAsOptions{})
			resp.Diagnostics.Append(diags...)
			if resp.Diagnostics.HasError() {
				return
			}

			uploadURL := contentModel.URL.ValueString()
			tflog.Debug(ctx, "Opening URL stream for volume upload", map[string]any{
				"url": uploadURL,
			})

			// Open the URL stream
			stream, err := OpenURLStream(ctx, uploadURL)
			if err != nil {
				resp.Diagnostics.AddError(
					"Failed to Open URL",
					fmt.Sprintf("Could not open URL for upload: %s", err),
				)
				return
			}
			uploadStream = stream
			uploadCapacity = stream.Size

			logFields := map[string]any{"url": uploadURL}
			if uploadCapacity != nil {
				logFields["size"] = *uploadCapacity
			}
			tflog.Info(ctx, "URL stream opened", logFields)
		}
	}

	// Determine volume capacity independently from upload length. A configured
	// capacity may intentionally be larger than the source image.
	xmlModel := model.StorageVolumeModel
	var volumeCapacity uint64 // in bytes
	hasCapacity := !model.Capacity.IsNull() && !model.Capacity.IsUnknown()
	if hasCapacity {
		volumeCapacity, err = capacityInBytes(model.Capacity, model.CapacityUnit)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("capacity"), "Invalid Capacity", err.Error())
			return
		}
		// The file of an image can be larger than the disk in it, so only
		// check raw content here. Images are checked after the upload.
		format := volumeFormat(model.Target)
		if (format == "" || format == "raw") && uploadCapacity != nil && volumeCapacity < uint64(*uploadCapacity) {
			resp.Diagnostics.AddAttributeError(
				path.Root("capacity"),
				"Insufficient Capacity",
				fmt.Sprintf("Configured volume capacity of %d bytes is smaller than upload content length %d", volumeCapacity, *uploadCapacity),
			)
			return
		}
	} else if uploadCapacity != nil {
		volumeCapacity = uint64(*uploadCapacity)
		if _, err := sizeInBytes(1, model.CapacityUnit.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("capacity_unit"), "Invalid Capacity Unit", err.Error())
			return
		}
		// The content length is in bytes, whatever capacity_unit says.
		xmlModel.Capacity = types.Int64Value(*uploadCapacity)
		xmlModel.CapacityUnit = types.StringNull()
	} else if uploadStream != nil {
		resp.Diagnostics.AddError(
			"Missing Capacity",
			"Volume capacity is required when the upload source does not provide Content-Length",
		)
		return
	} else {
		resp.Diagnostics.AddError(
			"Missing Capacity",
			"Volume capacity is required when not uploading from a URL",
		)
		return
	}

	// Without a format libvirt creates a raw file and reserves its full size.
	// An uploaded qcow2 image keeps that space, and libvirt then refuses to
	// resize it if the file system needs a little more than the size (ext4 does).
	if uploadStream != nil && volumeFormat(model.Target) == "" && (model.Allocation.IsNull() || model.Allocation.IsUnknown()) {
		image, err := uploadStream.isQcow2()
		if err == nil && image {
			image, err = r.poolStoresFiles(pool)
		}
		if err != nil {
			_ = uploadStream.Reader.Close()
			resp.Diagnostics.AddError("Volume Creation Failed", err.Error())
			return
		}
		if image {
			xmlModel.Allocation = types.Int64Value(0)
		}
	}

	// Convert model to libvirt XML using generated conversion
	volumeDef, err := generated.StorageVolumeToXML(ctx, &xmlModel)
	if err != nil {
		resp.Diagnostics.AddError(
			"Model to XML Conversion Failed",
			fmt.Sprintf("Failed to convert model to XML: %s", err),
		)
		return
	}

	// Marshal to XML
	xmlDoc, err := volumeDef.Marshal()
	if err != nil {
		resp.Diagnostics.AddError(
			"XML Marshaling Failed",
			fmt.Sprintf("Failed to marshal storage volume XML: %s", err),
		)
		return
	}

	tflog.Debug(ctx, "Generated volume XML", map[string]any{"xml": xmlDoc})

	// Create the volume
	volume, err := r.client.Libvirt().StorageVolCreateXML(pool, xmlDoc, 0)
	if err != nil {
		resp.Diagnostics.AddError(
			"Volume Creation Failed",
			fmt.Sprintf("Failed to create storage volume: %s", err),
		)
		return
	}

	// Set the ID (use key)
	model.ID = types.StringValue(volume.Key)
	model.Key = types.StringValue(volume.Key)

	tflog.Info(ctx, "Created storage volume", map[string]any{
		"key":  volume.Key,
		"name": volumeName,
	})

	// Upload content if we have a stream
	if uploadStream != nil {
		defer func() {
			if err := uploadStream.Reader.Close(); err != nil {
				tflog.Warn(ctx, "Failed to close upload stream", map[string]any{
					"error": err.Error(),
				})
			}
		}()

		uploadLength := volumeCapacity
		if uploadCapacity != nil {
			uploadLength = uint64(*uploadCapacity)
		}

		tflog.Info(ctx, "Uploading content to volume", map[string]any{
			"size": uploadLength,
		})

		volumeCleanup := func() {
			if delErr := r.client.Libvirt().StorageVolDelete(volume, 0); delErr != nil {
				tflog.Warn(ctx, "Failed to delete volume during cleanup", map[string]any{
					"error": delErr.Error(),
				})
			}
		}

		_, createdCapacity, _, err := r.client.Libvirt().StorageVolGetInfo(volume)
		if err != nil {
			volumeCleanup()
			resp.Diagnostics.AddError("Volume Upload Failed", fmt.Sprintf("Failed to read the size of the volume: %s", err))
			return
		}

		// Upload the content using StorageVolUpload
		// The 0 flag means start at offset 0; length is the source byte count.
		err = r.client.Libvirt().StorageVolUpload(volume, uploadStream.Reader, 0, uploadLength, 0)
		if err != nil {
			// Upload failed, try to clean up the volume (ignore cleanup errors to preserve original error)
			volumeCleanup()
			resp.Diagnostics.AddError(
				"Volume Upload Failed",
				fmt.Sprintf("Failed to upload content to volume: %s", err),
			)
			return
		}

		tflog.Info(ctx, "Successfully uploaded content to volume", map[string]any{
			"bytes": uploadCapacity,
		})

		// Without a configured format libvirt has to look at the content before
		// it knows the size.
		if volumeFormat(model.Target) == "" {
			if err := r.refreshPool(ctx, pool); err != nil {
				volumeCleanup()
				resp.Diagnostics.AddError("Volume Upload Failed", err.Error())
				return
			}
		}
		if hasCapacity {
			if err := r.fitUploadedVolume(volume, createdCapacity, volumeCapacity); err != nil {
				volumeCleanup()
				resp.Diagnostics.AddAttributeError(path.Root("capacity"), "Capacity Not Applied", err.Error())
				return
			}
		} else if model.CapacityUnit.ValueString() != "" {
			// Not configured: save the size in the configured unit.
			_, size, _, err := r.client.Libvirt().StorageVolGetInfo(volume)
			if err == nil {
				model.Capacity, err = capacityInUnit(size, model.CapacityUnit)
			}
			if err != nil {
				volumeCleanup()
				resp.Diagnostics.AddAttributeError(path.Root("capacity_unit"), "Invalid Capacity Unit", err.Error())
				return
			}
		}
	}

	// Save the plan for preserving user intent
	planModel := model.StorageVolumeModel

	// Read back the full state
	resp.Diagnostics.Append(r.readVolume(ctx, &model, volume, &planModel)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(markVolumeConfigured(ctx, resp.Private, &model)...)

	resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
}

// Read reads the storage volume state
func (r *VolumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var model VolumeResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// After import only identity fields are populated. In that sparse state,
	// read all XML-backed fields instead of preserving absent prior config.
	isImport := model.Name.IsNull() || model.Name.IsUnknown()
	var plan *generated.StorageVolumeModel
	if !isImport {
		plan = &model.StorageVolumeModel
	}

	priorTarget, priorBackingStore := model.Target, model.BackingStore

	// Look up the volume by key
	volume, err := r.client.Libvirt().StorageVolLookupByKey(model.Key.ValueString())
	if err != nil {
		resp.Diagnostics.AddWarning(
			"Volume Not Found",
			fmt.Sprintf("Storage volume not found, removing from state: %s", err),
		)
		resp.State.RemoveResource(ctx)
		return
	}

	// Read the volume state (use current state as plan to preserve user intent)
	resp.Diagnostics.Append(r.readVolume(ctx, &model, volume, plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// These settings only matter at creation. libvirt reports what the file is
	// like now; ignore what happened to it since.
	if !isImport {
		var diags diag.Diagnostics
		model.Target, diags = withConfiguredTarget(ctx, model.Target, priorTarget)
		resp.Diagnostics.Append(diags...)
		model.BackingStore = priorBackingStore
		if resp.Diagnostics.HasError() {
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
}

// readVolume reads volume state from libvirt and populates the model
// plan parameter is used to preserve user intent (only populate fields user specified)
func (r *VolumeResource) readVolume(ctx context.Context, model *VolumeResourceModel, volume golibvirt.StorageVol, plan *generated.StorageVolumeModel) diag.Diagnostics {
	var diags diag.Diagnostics

	// Get volume XML
	xmlDoc, err := r.client.Libvirt().StorageVolGetXMLDesc(volume, 0)
	if err != nil {
		diags.AddError(
			"Failed to Get Volume XML",
			fmt.Sprintf("Could not retrieve storage volume XML: %s", err),
		)
		return diags
	}

	// Parse XML
	var volumeDef libvirtxml.StorageVolume
	if err := volumeDef.Unmarshal(xmlDoc); err != nil {
		diags.AddError(
			"Failed to Parse Volume XML",
			fmt.Sprintf("Could not parse storage volume XML: %s", err),
		)
		return diags
	}

	// Convert XML to model using generated conversion
	volumeModel, err := generated.StorageVolumeFromXML(ctx, &volumeDef, plan)
	if err != nil {
		diags.AddError(
			"XML to Model Conversion Failed",
			fmt.Sprintf("Failed to convert XML to model: %s", err),
		)
		return diags
	}

	diags.Append(preserveVolumeTargetPermissionsMode(ctx, volumeModel, plan)...)
	if diags.HasError() {
		return diags
	}

	// Update the embedded model
	model.StorageVolumeModel = *volumeModel
	model.ID = types.StringValue(volume.Key)
	model.Key = types.StringValue(volume.Key)
	model.Pool = types.StringValue(volume.Pool)

	// Populate computed fields that generated conversion might skip
	// target.path is Computed, always populate it
	if volumeDef.Target != nil && volumeDef.Target.Path != "" {
		// Populate top-level path for convenience
		model.Path = types.StringValue(volumeDef.Target.Path)

		// Extract current target from the model (already properly converted)
		if !model.Target.IsNull() {
			var targetModel generated.StorageVolumeTargetModel
			targetDiags := model.Target.As(ctx, &targetModel, basetypes.ObjectAsOptions{})
			diags.Append(targetDiags...)
			if !diags.HasError() {
				// Update just the path field
				targetModel.Path = types.StringValue(volumeDef.Target.Path)

				// Write back
				targetObj, objDiags := types.ObjectValueFrom(ctx, generated.StorageVolumeTargetAttributeTypes(), targetModel)
				diags.Append(objDiags...)
				if !diags.HasError() {
					model.Target = targetObj
				}
			}
		}
	}

	return diags
}

// Update grows the volume, and saves the configuration to a state that may hold
// values read from the volume instead. Every other change is planned as a
// replacement and must not get here.
func (r *VolumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state VolumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Undo everything that is handled here; the rest must be unchanged.
	var diags diag.Diagnostics
	configured := volumeConfigured(ctx, req.Private, req.State, &resp.Diagnostics)
	rest := plan
	rest.Capacity, rest.CapacityUnit = state.Capacity, state.CapacityUnit
	if rest.Allocation.IsUnknown() || !configured {
		rest.Allocation = state.Allocation
	}
	if rest.Physical.IsUnknown() {
		rest.Physical = state.Physical
	}
	if !configured {
		rest.AllocationUnit, rest.PhysicalUnit = state.AllocationUnit, state.PhysicalUnit
		if rest.Type.IsNull() {
			rest.Type = state.Type
		}
	}
	if contentOnlySaved(ctx, state.Create, req.Private, req.State, &resp.Diagnostics) {
		rest.Create = state.Create
	}
	rest.Target, diags = ignoreSavedOnly(ctx, "target", plan.Target, state.Target, configured)
	resp.Diagnostics.Append(diags...)
	rest.BackingStore, diags = ignoreSavedOnly(ctx, "backing_store", plan.BackingStore, state.BackingStore, configured)
	resp.Diagnostics.Append(diags...)
	unchanged := req.State
	resp.Diagnostics.Append(unchanged.Set(ctx, &rest)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !unchanged.Raw.Equal(req.State.Raw) {
		resp.Diagnostics.AddError(
			"Update Not Supported",
			"Only the capacity of a storage volume can be updated. All other changes require replacement.",
		)
		return
	}

	before, err := capacityInBytes(state.Capacity, state.CapacityUnit)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("capacity"), "Invalid Capacity In State", err.Error())
		return
	}
	if plan.Capacity.IsUnknown() {
		// Not configured: keep the size, in the configured unit.
		plan.Capacity, err = capacityInUnit(before, plan.CapacityUnit)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("capacity_unit"), "Invalid Capacity Unit", err.Error())
			return
		}
	}
	wanted, err := capacityInBytes(plan.Capacity, plan.CapacityUnit)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("capacity"), "Invalid Capacity", err.Error())
		return
	}
	if wanted == before {
		if plan.Allocation.IsUnknown() {
			plan.Allocation = state.Allocation
		}
		plan.Physical = rest.Physical
	} else {
		r.updateCapacity(ctx, &plan, wanted, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	resp.Diagnostics.Append(markVolumeConfigured(ctx, resp.Private, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete deletes the storage volume
func (r *VolumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var model VolumeResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	volumeName := model.Name.ValueString()

	tflog.Debug(ctx, "Deleting storage volume", map[string]any{
		"name": volumeName,
		"key":  model.Key.ValueString(),
	})

	// Look up the volume by key
	volume, err := r.client.Libvirt().StorageVolLookupByKey(model.Key.ValueString())
	if err != nil {
		// Volume doesn't exist, consider it deleted
		tflog.Info(ctx, "Storage volume not found, considering deleted", map[string]any{
			"name": volumeName,
		})
		return
	}

	// Delete the volume
	if err := r.client.Libvirt().StorageVolDelete(volume, 0); err != nil {
		resp.Diagnostics.AddError(
			"Failed to Delete Volume",
			fmt.Sprintf("Could not delete storage volume: %s", err),
		)
		return
	}

	tflog.Info(ctx, "Deleted storage volume", map[string]any{
		"name": volumeName,
	})
}

// ImportState imports an existing storage volume
func (r *VolumeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
	resource.ImportStatePassthroughID(ctx, path.Root("key"), req, resp)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, volumeImportedKey, []byte("true"))...)
}
