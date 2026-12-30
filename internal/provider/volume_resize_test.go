package provider

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	libvirtclient "github.com/dmacvicar/terraform-provider-libvirt/v2/internal/libvirt"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"libvirt.org/go/libvirtxml"
)

func TestSizeInBytes(t *testing.T) {
	for _, tt := range []struct {
		value int64
		unit  string
		want  uint64 // 0: error
	}{
		{5, "", 5}, {5, "bytes", 5}, {5, "B", 5},
		{1, "K", 1024}, {1, "KiB", 1024}, {1, "kib", 1024}, {1, "KB", 1000},
		{1, "GiB", 1 << 30}, {1, "gib", 1 << 30}, {2, "T", 2 << 40}, {7, "EiB", 7 << 60},
		{8, "EiB", 0}, {1, "XiB", 0}, {1, "GiBs", 0}, {-1, "", 0},
	} {
		got, err := sizeInBytes(tt.value, tt.unit)
		if got != tt.want || (err != nil) != (tt.want == 0) {
			t.Errorf("sizeInBytes(%d, %q) = %d, %v; want %d", tt.value, tt.unit, got, err, tt.want)
		}
	}
}

func TestDomainUsesVolume(t *testing.T) {
	for source, want := range map[string]bool{
		`<source file="/pool/a"/>`:          true,
		`<source file="/pool/b"/>`:          false,
		`<source dev="/pool/a"/>`:           true,
		`<source pool="p" volume="a"/>`:     true,
		`<source pool="other" volume="a"/>`: false,
		``:                                  false,
	} {
		kind := map[bool]string{true: "block", false: "file"}[bytes.Contains([]byte(source), []byte("dev="))]
		if bytes.Contains([]byte(source), []byte("volume=")) {
			kind = "volume"
		}
		var def libvirtxml.Domain
		xml := fmt.Sprintf(`<domain type="kvm"><devices><disk type=%q device="disk">%s<target dev="vda"/></disk></devices></domain>`, kind, source)
		if err := def.Unmarshal(xml); err != nil {
			t.Fatal(err)
		}
		if got := domainUsesVolume(&def, "p", "a", "/pool/a"); got != want {
			t.Errorf("%s: %v, want %v", source, got, want)
		}
	}
}

func TestDomainUsesVolumeIndirectly(t *testing.T) {
	for name, device := range map[string]string{
		"backing file": `<disk type="file"><source file="/pool/top"/><backingStore type="file"><source file="/pool/mid"/>` +
			`<backingStore type="file"><source file="/pool/a"/></backingStore></backingStore><target dev="vda"/></disk>`,
		"copy target": `<disk type="file"><source file="/pool/top"/><mirror type="file" job="copy"><source file="/pool/a"/></mirror><target dev="vda"/></disk>`,
		"file system": `<filesystem type="file"><source file="/pool/a"/><target dir="/"/></filesystem>`,
	} {
		var def libvirtxml.Domain
		if err := def.Unmarshal(`<domain type="kvm"><devices>` + device + `</devices></domain>`); err != nil {
			t.Fatal(err)
		}
		if !domainUsesVolume(&def, "p", "a", "/pool/a") {
			t.Errorf("%s: not found", name)
		}
		if domainUsesVolume(&def, "p", "b", "/pool/b") {
			t.Errorf("%s: found another volume", name)
		}
	}
}

func volumeAction(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("libvirt_volume.test", action)}}
}

func TestAccVolumeResource_growKeepsData(t *testing.T) {
	poolPath := t.TempDir()
	content := bytes.Repeat([]byte("volume data "), 1024*1024/12)
	source := filepath.Join(t.TempDir(), "source.img")
	if err := os.WriteFile(source, content, 0o644); err != nil {
		t.Fatal(err)
	}
	config := func(format, capacity string) string {
		return testAccVolumeResourceConfigResize(poolPath, format, capacity, "create = { content = { url = \""+source+"\" } }")
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config("raw", "")},
			{
				Config:           config("raw", "capacity = 2\n capacity_unit = \"MiB\""),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionUpdate),
				Check:            testAccCheckVolumeOnHost(2<<20, content),
			},
			{
				// Grown outside Terraform first.
				PreConfig: func() {
					if err := testAccGrowVolume(poolPath+"/test-volume-resize", 4<<20); err != nil {
						t.Fatal(err)
					}
				},
				Config:           config("raw", "capacity = 4\n capacity_unit = \"MiB\""),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionUpdate),
				Check:            testAccCheckVolumeOnHost(4<<20, content),
			},
			{
				// The plan cannot know that the volume is larger than the state says.
				PreConfig: func() {
					if err := testAccGrowVolume(poolPath+"/test-volume-resize", 8<<20); err != nil {
						t.Fatal(err)
					}
				},
				Config:      config("raw", "capacity = 6\n capacity_unit = \"MiB\""),
				ExpectError: regexp.MustCompile(`Shrinking\s+would\s+lose\s+data`),
			},
			{
				Config:           config("raw", "capacity = 3145728"),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionReplace),
				Check:            testAccCheckVolumeOnHost(3<<20, content),
			},
		},
	})
}

func TestAccVolumeResource_growQcow2(t *testing.T) {
	poolPath := t.TempDir()
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: testAccVolumeResourceConfigResize(poolPath, "qcow2", "capacity = 10485760", "")},
			{
				Config:           testAccVolumeResourceConfigResize(poolPath, "qcow2", "capacity = 20971520", ""),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionUpdate),
				Check:            testAccCheckVolumeOnHost(20971520, nil),
			},
		},
	})
}

func TestAccVolumeResource_growRefusedWhileDomainRuns(t *testing.T) {
	poolPath := t.TempDir()
	// QEMU runs as another user and must be able to reach the volume.
	for _, dir := range []string{filepath.Dir(poolPath), poolPath} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := func(capacity string, domain bool) string {
		c := testAccVolumeResourceConfigResize(poolPath, "raw", "capacity = "+capacity, "")
		if domain {
			c += `
resource "libvirt_domain" "test" {
  name    = "test-domain-volume-resize"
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
      source = { volume = { pool = libvirt_pool.test.name, volume = libvirt_volume.test.name } }
      target = { dev = "vda", bus = "virtio" }
    }]
  }
}
`
		}
		return c
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config("10485760", true)},
			{
				Config:      config("20971520", true),
				ExpectError: regexp.MustCompile(`"test-domain-volume-resize"\s+is\s+running`),
			},
			{
				Config: config("10485760", false),
				Check:  testAccCheckVolumeOnHost(10485760, nil),
			},
			{
				Config: config("20971520", false),
				Check:  testAccCheckVolumeOnHost(20971520, nil),
			},
		},
	})
}

func testAccGrowVolume(key string, capacity uint64) error {
	client, err := libvirtclient.NewClient(context.Background(), testAccLibvirtURI())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	volume, err := client.Libvirt().StorageVolLookupByKey(key)
	if err != nil {
		return err
	}
	return client.Libvirt().StorageVolResize(volume, capacity, 0)
}

// testAccCheckVolumeOnHost checks the real size of the volume, and what it starts with.
func testAccCheckVolumeOnHost(capacity uint64, content []byte) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		client, err := libvirtclient.NewClient(context.Background(), testAccLibvirtURI())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		volume, err := client.Libvirt().StorageVolLookupByKey(s.RootModule().Resources["libvirt_volume.test"].Primary.ID)
		if err != nil {
			return err
		}
		_, got, _, err := client.Libvirt().StorageVolGetInfo(volume)
		if err != nil {
			return err
		}
		if got != capacity {
			return fmt.Errorf("volume has %d bytes, want %d", got, capacity)
		}
		if content == nil {
			return nil
		}
		var data bytes.Buffer
		if err := client.Libvirt().StorageVolDownload(volume, &data, 0, uint64(len(content)), 0); err != nil {
			return err
		}
		if !bytes.Equal(data.Bytes(), content) {
			return fmt.Errorf("the data in the volume changed")
		}
		return nil
	}
}

func testAccVolumeResourceConfigResize(poolPath, format, capacity, create string) string {
	return fmt.Sprintf(`
resource "libvirt_pool" "test" {
  name = "test-pool-volume-resize"
  type = "dir"
  target = {
    path = %[1]q
  }
}

resource "libvirt_volume" "test" {
  name = "test-volume-resize"
  pool = libvirt_pool.test.name
  target = {
    format = { type = %[2]q }
  }
  %[3]s
  %[4]s
}
`, poolPath, format, capacity, create)
}
