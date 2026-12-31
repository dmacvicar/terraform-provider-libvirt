package provider

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	libvirtclient "github.com/dmacvicar/terraform-provider-libvirt/v2/internal/libvirt"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"libvirt.org/go/libvirtxml"
)

// volumeValue builds a value of the given type; attributes that are not set are null.
func volumeValue(t *testing.T, typ tftypes.Type, v any) tftypes.Value {
	t.Helper()
	obj, isObject := typ.(tftypes.Object)
	fields, isMap := v.(map[string]any)
	if !isObject || !isMap {
		return tftypes.NewValue(typ, v)
	}
	values := map[string]tftypes.Value{}
	for name, attrType := range obj.AttributeTypes {
		values[name] = volumeValue(t, attrType, fields[name])
	}
	for name := range fields {
		if _, ok := values[name]; !ok {
			t.Fatalf("no attribute %q", name)
		}
	}
	return tftypes.NewValue(typ, values)
}

func volumeWith(overrides map[string]any) map[string]any {
	v := map[string]any{
		"id": "/pool/test.qcow2", "key": "/pool/test.qcow2", "path": "/pool/test.qcow2",
		"name": "test.qcow2", "pool": "default",
		"capacity": 1024, "allocation": 512, "physical": 512,
		"target": volumeTarget(map[string]any{"owner": "0", "mode": "0640"}),
	}
	maps.Copy(v, overrides)
	return v
}

func volumeTarget(permissions any) map[string]any {
	return map[string]any{"path": "/pool/test.qcow2", "format": map[string]any{"type": "qcow2"}, "permissions": permissions}
}

func volumeBacking(path string, permissions any) map[string]any {
	return map[string]any{"path": path, "permissions": permissions}
}

// Plans, and applies unless the plan replaces the volume. No libvirt needed.
func TestVolumeResourceUpdatePlan(t *testing.T) {
	perms := func(owner, mode string) map[string]any { return map[string]any{"owner": owner, "mode": mode} }

	content := map[string]any{"content": map[string]any{"url": "file:///image"}}
	// What an import saves: everything libvirt reports.
	imported := func(overrides map[string]any) map[string]any {
		v := map[string]any{
			"type": "file", "capacity_unit": "bytes", "allocation_unit": "bytes", "physical_unit": "bytes",
			"target": map[string]any{
				"path": "/pool/test.qcow2", "format": map[string]any{"type": "qcow2"}, "compat": "1.1",
				"cluster_size": 65536, "cluster_size_unit": "bytes",
				"permissions": map[string]any{"owner": "0", "group": "0", "mode": "0600"},
				"timestamps":  map[string]any{"mtime": "1798643482.341961776"},
			},
		}
		maps.Copy(v, overrides)
		return v
	}

	touched := func(mtime string) map[string]any {
		target := volumeTarget(perms("0", "0640"))
		target["timestamps"] = map[string]any{"mtime": mtime}
		return target
	}

	tests := map[string]struct {
		state, config map[string]any
		configured    bool // the state is marked as holding the configuration
		imported      bool
		stale         bool           // marked, but an older version changed the state since
		wantState     map[string]any // after apply, if not the same as config
		replace, warn bool
		planOnly      bool // applying needs libvirt
	}{
		"nothing changed":       {configured: true},
		"nothing changed, old":  {},
		"owner edited":          {config: map[string]any{"target": volumeTarget(perms("107", "0640"))}, configured: true, replace: true},
		"mode edited":           {config: map[string]any{"target": volumeTarget(perms("0", "0600"))}, configured: true, replace: true},
		"mode written shorter":  {config: map[string]any{"target": volumeTarget(perms("0", "640"))}, configured: true},
		"permissions removed":   {config: map[string]any{"target": volumeTarget(nil)}, configured: true, replace: true},
		"owner differs, old":    {config: map[string]any{"target": volumeTarget(perms("107", "0640"))}, warn: true},
		"removed, old":          {config: map[string]any{"target": volumeTarget(nil)}},
		"group added, old":      {config: map[string]any{"target": volumeTarget(map[string]any{"owner": "0", "group": "0", "mode": "0640"})}, replace: true},
		"permissions added old": {state: map[string]any{"target": volumeTarget(nil)}, replace: true},
		"format and owner, old": {config: map[string]any{"target": map[string]any{"path": "/pool/test.qcow2", "format": map[string]any{"type": "raw"}, "permissions": perms("107", "0640")}}, replace: true},
		"backing file owner, old": {
			state:  map[string]any{"backing_store": volumeBacking("/pool/base", perms("958", "0640"))},
			config: map[string]any{"backing_store": volumeBacking("/pool/base", perms("0", "0640"))}, warn: true,
		},
		"backing file owner edited": {
			state:      map[string]any{"backing_store": volumeBacking("/pool/base", perms("958", "0640"))},
			config:     map[string]any{"backing_store": volumeBacking("/pool/base", perms("0", "0640"))},
			configured: true, replace: true,
		},
		"backing file changed": {
			state:  map[string]any{"backing_store": volumeBacking("/pool/base", nil)},
			config: map[string]any{"backing_store": volumeBacking("/pool/other", nil)}, replace: true,
		},
		"owner differs and capacity edited, old": {
			config: map[string]any{"target": volumeTarget(perms("107", "0640")), "capacity": 2048}, warn: true, planOnly: true,
		},
		"capacity larger":                 {config: map[string]any{"capacity": 2048}, planOnly: true},
		"capacity smaller":                {config: map[string]any{"capacity": 1023}, replace: true},
		"capacity unit larger":            {config: map[string]any{"capacity_unit": "kib"}, planOnly: true},
		"capacity unit smaller":           {state: map[string]any{"capacity_unit": "KiB"}, config: map[string]any{"capacity_unit": "KB"}, replace: true},
		"same size, other unit":           {config: map[string]any{"capacity": 1, "capacity_unit": "KiB"}},
		"allocation unit edited":          {config: map[string]any{"allocation_unit": "KiB"}, configured: true, replace: true},
		"physical unit edited":            {config: map[string]any{"physical_unit": "KiB"}, configured: true, replace: true},
		"import, same volume":             {state: imported(nil), imported: true},
		"import, no target":               {state: imported(nil), config: map[string]any{"target": nil}, imported: true},
		"import, other size unit":         {state: imported(nil), config: map[string]any{"capacity": 1, "capacity_unit": "KiB"}, imported: true},
		"import, initial allocation":      {state: imported(nil), config: map[string]any{"allocation": 0}, imported: true},
		"import, cluster size unit":       {state: imported(nil), config: map[string]any{"target": map[string]any{"format": map[string]any{"type": "qcow2"}, "cluster_size": 64, "cluster_size_unit": "KiB"}}, imported: true},
		"import, other cluster size":      {state: imported(nil), config: map[string]any{"target": map[string]any{"format": map[string]any{"type": "qcow2"}, "cluster_size": 128, "cluster_size_unit": "KiB"}}, imported: true, replace: true},
		"import, other type":              {state: imported(nil), config: map[string]any{"type": "block"}, imported: true, replace: true},
		"import, other format":            {state: imported(nil), config: map[string]any{"target": map[string]any{"format": map[string]any{"type": "raw"}}}, imported: true, replace: true},
		"import, smaller":                 {state: imported(nil), config: map[string]any{"capacity": 1000}, imported: true, replace: true},
		"import, other owner":             {state: imported(nil), config: map[string]any{"target": volumeTarget(perms("107", "0600"))}, imported: true, warn: true},
		"import, same backing file":       {state: imported(map[string]any{"backing_store": volumeBacking("/pool/base", perms("0", "0644"))}), config: map[string]any{"backing_store": volumeBacking("/pool/base", nil)}, imported: true},
		"import, other backing file":      {state: imported(map[string]any{"backing_store": volumeBacking("/pool/base", nil)}), config: map[string]any{"backing_store": volumeBacking("/pool/other", nil)}, imported: true, replace: true},
		"import, content configured":      {state: imported(nil), config: map[string]any{"create": content}, imported: true, warn: true},
		"content added, not imported":     {config: map[string]any{"create": content}, replace: true},
		"content added after first apply": {config: map[string]any{"create": content}, imported: true, configured: true, replace: true},
		"allocation edited":               {config: map[string]any{"allocation": 0}, configured: true, replace: true},
		"type removed":                    {state: map[string]any{"type": "file"}, configured: true, replace: true},
		"timestamps differ":               {state: map[string]any{"target": touched("1")}, config: map[string]any{"target": touched("2")}, configured: true},
		"import, timestamps differ":       {state: imported(map[string]any{"target": touched("1")}), config: map[string]any{"target": touched("2")}, imported: true},
		"import, label configured":        {state: imported(nil), config: map[string]any{"target": volumeTarget(map[string]any{"owner": "0", "label": "x"})}, imported: true, warn: true},
		"owner saved by older version":    {config: map[string]any{"target": volumeTarget(perms("107", "0640"))}, stale: true, warn: true},
		"unit without capacity":           {config: map[string]any{"capacity": nil, "capacity_unit": "KiB"}, wantState: map[string]any{"capacity": 1, "capacity_unit": "KiB"}},
		"type edited":                     {config: map[string]any{"type": "file"}, replace: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			server := providerserver.NewProtocol6(New("test")())()
			schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
			if err != nil {
				t.Fatal(err)
			}
			typ := schemas.ResourceSchemas["libvirt_volume"].ValueType()
			dynamic := func(v map[string]any) *tfprotov6.DynamicValue {
				d, err := tfprotov6.NewDynamicValue(typ, volumeValue(t, typ, v))
				if err != nil {
					t.Fatal(err)
				}
				return &d
			}
			noErrors := func(diags []*tfprotov6.Diagnostic) (warned bool) {
				for _, d := range diags {
					if d.Severity == tfprotov6.DiagnosticSeverityError {
						t.Fatalf("%s: %s", d.Summary, d.Detail)
					}
					warned = true
				}
				return warned
			}

			// An imported volume is planned with a config that only has what users write.
			if tt.imported && !tt.configured && tt.config["target"] == nil {
				if _, removed := tt.config["target"]; !removed {
					tt.config = maps.Clone(tt.config)
					if tt.config == nil {
						tt.config = map[string]any{}
					}
					tt.config["target"] = map[string]any{"format": map[string]any{"type": "qcow2"}}
				}
			}

			// Terraform proposes the prior value for computed attributes that
			// are not configured. That includes target.path.
			state := volumeWith(tt.state)
			proposed := volumeWith(tt.config)
			config := volumeWith(tt.config)
			for _, computed := range []string{"id", "key", "path", "physical", "allocation"} {
				if _, set := tt.config[computed]; !set {
					config[computed] = nil
				}
			}
			if config["capacity"] == nil {
				proposed["capacity"] = state["capacity"]
			}
			if target, ok := config["target"].(map[string]any); ok {
				target = maps.Clone(target)
				target["path"] = "/pool/test.qcow2"
				proposed["target"] = target
				target = maps.Clone(target)
				target["path"] = nil
				config["target"] = target
			}

			marks := map[string][]byte{}
			fingerprint := func(v map[string]any) []byte {
				var schemaResp fwresource.SchemaResponse
				NewVolumeResource().Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
				s := tfsdk.State{Schema: schemaResp.Schema, Raw: volumeValue(t, typ, v)}
				var settings volumeSettings
				if s.GetAttribute(ctx, path.Root("target"), &settings.target).HasError() ||
					s.GetAttribute(ctx, path.Root("backing_store"), &settings.backingStore).HasError() {
					t.Fatal("cannot read the settings")
				}
				return settings.fingerprint()
			}
			if tt.configured {
				marks[volumeConfiguredKey] = fingerprint(state)
			}
			if tt.stale {
				marks[volumeConfiguredKey] = fingerprint(volumeWith(map[string]any{"target": volumeTarget(perms("958", "0640"))}))
			}
			if tt.imported {
				marks[volumeImportedKey] = []byte("true")
			}
			private, err := json.Marshal(marks)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
				TypeName: "libvirt_volume", PriorState: dynamic(state), ProposedNewState: dynamic(proposed),
				Config: dynamic(config), PriorPrivate: private,
			})
			if err != nil {
				t.Fatal(err)
			}
			if warned := noErrors(plan.Diagnostics); warned != tt.warn {
				t.Errorf("warning = %v, want %v", warned, tt.warn)
			}
			if replace := len(plan.RequiresReplace) > 0; replace != tt.replace {
				t.Fatalf("replace = %v (%v), want %v", replace, plan.RequiresReplace, tt.replace)
			}
			if tt.replace || tt.planOnly {
				return
			}

			applied, err := server.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{
				TypeName: "libvirt_volume", PriorState: dynamic(state), PlannedState: plan.PlannedState,
				Config: dynamic(config), PlannedPrivate: plan.PlannedPrivate,
			})
			if err != nil {
				t.Fatal(err)
			}
			noErrors(applied.Diagnostics)
			got, err := applied.NewState.Unmarshal(typ)
			if err != nil {
				t.Fatal(err)
			}
			want := maps.Clone(proposed)
			maps.Copy(want, tt.wantState)
			if name == "mode written shorter" {
				want = state // same mode, so the state is left alone
			}
			if diff, err := got.Diff(volumeValue(t, typ, want)); err != nil || len(diff) > 0 {
				t.Errorf("state after apply: %v %v", diff, err)
			}
			clear(marks)
			if err := json.Unmarshal(applied.Private, &marks); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(marks[volumeConfiguredKey], fingerprint(want)) {
				t.Errorf("state is not marked after apply: %s", applied.Private)
			}
		})
	}
}

// The path is the only part of target that follows the volume, and does not
// make the state look edited.
func TestVolumeTargetFollowsPath(t *testing.T) {
	types := map[string]attr.Type{"path": basetypes.StringType{}, "compat": basetypes.StringType{}}
	target := func(path, compat string) basetypes.ObjectValue {
		return basetypes.NewObjectValueMust(types, map[string]attr.Value{
			"path": basetypes.NewStringValue(path), "compat": basetypes.NewStringValue(compat),
		})
	}
	got, diags := withConfiguredTarget(context.Background(), target("/dev/new", "0.10"), target("/dev/old", "1.1"))
	if diags.HasError() || !got.Equal(target("/dev/new", "1.1")) {
		t.Errorf("got %s %v", got, diags)
	}
	print := func(path, compat string) string {
		return string(volumeSettings{target: target(path, compat)}.fingerprint())
	}
	if print("/dev/old", "1.1") != print("/dev/new", "1.1") {
		t.Error("the path changes the fingerprint")
	}
	if print("/dev/old", "1.1") == print("/dev/old", "0.10") {
		t.Error("a setting does not change the fingerprint")
	}
}

// Starting a domain changes the owner of its volumes. Stopping it does not
// change back the owner of a base volume. Neither may show up in a plan.
func TestAccVolumeResource_ownerChangedByDomain(t *testing.T) {
	poolPath := t.TempDir()
	// QEMU runs as another user and must be able to reach the volumes.
	for _, dir := range []string{filepath.Dir(poolPath), poolPath} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	emptyPlan := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccVolumeResourceConfigOwner(poolPath, "0", true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("libvirt_domain.test", "running", "true"),
					testAccCheckVolumeOwnerOnHost(t, "libvirt_volume.base", false),
					testAccCheckVolumeOwnerOnHost(t, "libvirt_volume.overlay", false),
				),
			},
			{
				Config:           testAccVolumeResourceConfigOwner(poolPath, "0", true),
				ConfigPlanChecks: emptyPlan,
			},
			{
				// The domain is gone.
				Config: testAccVolumeResourceConfigOwner(poolPath, "0", false),
				Check:  testAccCheckVolumeOwnerOnHost(t, "libvirt_volume.base", false),
			},
			{
				Config:           testAccVolumeResourceConfigOwner(poolPath, "0", false),
				ConfigPlanChecks: emptyPlan,
			},
			{
				// Editing the owner still replaces the volume.
				Config: testAccVolumeResourceConfigOwner(poolPath, "1", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("libvirt_volume.base", plancheck.ResourceActionReplace),
				}},
				Check: testAccCheckVolumeOwnerOnHost(t, "libvirt_volume.base", true),
			},
		},
	})
}

// libvirt detects the format again whenever it looks at the file. A different
// result must not replace the volume.
func TestAccVolumeResource_formatDetectedAgain(t *testing.T) {
	poolPath := t.TempDir()
	config := testAccVolumeResourceConfigResize(poolPath, "raw", "capacity = 1048576", "")

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					if err := testAccMakeVolumeLookLikeQcow2(poolPath + "/test-volume-resize"); err != nil {
						t.Fatal(err)
					}
				},
				Config:           config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
		},
	})
}

func testAccMakeVolumeLookLikeQcow2(key string) error {
	client, err := libvirtclient.NewClient(context.Background(), testAccLibvirtURI())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	volume, err := client.Libvirt().StorageVolLookupByKey(key)
	if err != nil {
		return err
	}

	// Version 2 header: 64 KiB clusters, 1 MiB, tables in the next clusters.
	header := make([]byte, 65536)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint32(header[4:], 2)
	binary.BigEndian.PutUint32(header[20:], 16)
	binary.BigEndian.PutUint64(header[24:], 1048576)
	binary.BigEndian.PutUint32(header[36:], 1)
	binary.BigEndian.PutUint64(header[40:], 0x30000)
	binary.BigEndian.PutUint64(header[48:], 0x10000)
	binary.BigEndian.PutUint32(header[56:], 1)
	if err := client.Libvirt().StorageVolUpload(volume, bytes.NewReader(header), 0, uint64(len(header)), 0); err != nil {
		return err
	}
	pool, err := client.Libvirt().StoragePoolLookupByName(volume.Pool)
	if err != nil {
		return err
	}

	// The upload starts a refresh of its own, so the format may take a moment.
	for range 20 {
		_ = client.Libvirt().StoragePoolRefresh(pool, 0)
		xml, err := client.Libvirt().StorageVolGetXMLDesc(volume, 0)
		if err != nil {
			return err
		}
		if strings.Contains(xml, `<format type='qcow2'/>`) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("libvirt did not detect the new format")
}

// testAccCheckVolumeOwnerOnHost checks whether the owner libvirt reports is the one in the state.
func testAccCheckVolumeOwnerOnHost(t *testing.T, name string, same bool) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		volume := s.RootModule().Resources[name].Primary
		ctx := context.Background()
		client, err := libvirtclient.NewClient(ctx, testAccLibvirtURI())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		found, err := client.Libvirt().StorageVolLookupByKey(volume.Attributes["key"])
		if err != nil {
			return err
		}
		xml, err := client.Libvirt().StorageVolGetXMLDesc(found, 0)
		if err != nil {
			return err
		}
		var def libvirtxml.StorageVolume
		if err := def.Unmarshal(xml); err != nil {
			return err
		}
		onHost, inState := def.Target.Permissions.Owner, volume.Attributes["target.permissions.owner"]
		if !same && onHost == inState {
			// With dynamic_ownership = 0 in qemu.conf libvirt leaves the owner alone.
			t.Logf("%s: libvirt did not change the owner (%s) on this host", name, onHost)
			return nil
		}
		if same && onHost != inState {
			return fmt.Errorf("%s: owner is %s on the host and %s in the state", name, onHost, inState)
		}
		return nil
	}
}

func testAccVolumeResourceConfigOwner(poolPath, owner string, domain bool) string {
	config := fmt.Sprintf(`
resource "libvirt_pool" "test" {
  name = "test-pool-volume-owner"
  type = "dir"
  target = {
    path = %[1]q
  }
}

resource "libvirt_volume" "base" {
  name     = "test-volume-owner-base.qcow2"
  pool     = libvirt_pool.test.name
  capacity = 10485760
  target = {
    format      = { type = "qcow2" }
    permissions = { owner = %[2]q, group = "0", mode = "0644" }
  }
}

resource "libvirt_volume" "overlay" {
  name     = "test-volume-owner.qcow2"
  pool     = libvirt_pool.test.name
  capacity = 10485760
  target = {
    format      = { type = "qcow2" }
    permissions = { owner = "0", group = "0", mode = "0644" }
  }
  backing_store = {
    path        = libvirt_volume.base.path
    format      = { type = "qcow2" }
    permissions = { owner = %[2]q, group = "0", mode = "0644" }
  }
}
`, poolPath, owner)
	if domain {
		config += `
resource "libvirt_domain" "test" {
  name    = "test-domain-volume-owner"
  memory  = 128
  vcpu    = 1
  type    = "kvm"
  running = true

  os = {
    type    = "hvm"
    arch    = "x86_64"
    machine = "q35"
  }

  devices = {
    disks = [{
      driver = { name = "qemu", type = "qcow2" }
      source = { file = { file = libvirt_volume.overlay.path } }
      target = { dev = "vda", bus = "virtio" }
    }]
  }
}
`
	}
	return config
}
