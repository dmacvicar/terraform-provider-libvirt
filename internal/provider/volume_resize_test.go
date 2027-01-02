package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

func TestVolumeUses(t *testing.T) {
	const disk = `<disk type="file"><source file="/pool/a"/><target dev="vda"/>%s</disk>`
	for name, tt := range map[string]struct {
		devices string
		disks   int
		other   bool
	}{
		"writable disk":        {fmt.Sprintf(disk, ""), 1, false},
		"read-only disk":       {fmt.Sprintf(disk, "<readonly/>"), 0, true},
		"transient disk":       {fmt.Sprintf(disk, "<transient/>"), 0, true},
		"disk being copied":    {fmt.Sprintf(disk, `<mirror type="file" job="copy"><source file="/pool/copy"/></mirror>`), 0, true},
		"attached twice":       {fmt.Sprintf(disk, "") + `<disk type="file"><source file="/pool/a"/><target dev="vdb"/></disk>`, 2, false},
		"disk and file system": {fmt.Sprintf(disk, "") + `<filesystem type="file"><source file="/pool/a"/><target dir="/"/></filesystem>`, 1, true},
		"another volume":       {`<disk type="file"><source file="/pool/b"/><target dev="vda"/></disk>`, 0, false},
	} {
		var def libvirtxml.Domain
		if err := def.Unmarshal(`<domain type="kvm"><devices>` + tt.devices + `</devices></domain>`); err != nil {
			t.Fatal(err)
		}
		disks, other := volumeUses(&def, "p", "a", "/pool/a")
		if len(disks) != tt.disks || other != tt.other {
			t.Errorf("%s: disks %v, other %v; want %d disks, other %v", name, disks, other, tt.disks, tt.other)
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

func TestAccVolumeResource_growWhileDomainRuns(t *testing.T) {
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
				// The domain resizes its disk, so the guest sees the new size too.
				Config:           config("20971520", true),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionUpdate),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckVolumeOnHost(20971520, nil),
					testAccCheckDomainDiskSize("test-domain-volume-resize", "vda", 20971520),
				),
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

// testAccCheckDomainDiskSize checks the size that the running domain sees.
func testAccCheckDomainDiskSize(name, disk string, capacity uint64) resource.TestCheckFunc {
	return func(*terraform.State) error {
		client, err := libvirtclient.NewClient(context.Background(), testAccLibvirtURI())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		domain, err := client.Libvirt().DomainLookupByName(name)
		if err != nil {
			return err
		}
		_, got, _, err := client.Libvirt().DomainGetBlockInfo(domain, disk, 0)
		if err != nil {
			return err
		}
		if got != capacity {
			return fmt.Errorf("disk %s of domain %s has %d bytes, want %d", disk, name, got, capacity)
		}
		return nil
	}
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

// testAccCheckVolumeAllocation checks the space the volume uses on the host.
func testAccCheckVolumeAllocation(atLeast, below uint64) resource.TestCheckFunc {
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
		_, _, got, err := client.Libvirt().StorageVolGetInfo(volume)
		if err != nil {
			return err
		}
		if got < atLeast || got >= below {
			return fmt.Errorf("volume uses %d bytes, want at least %d and less than %d", got, atLeast, below)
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

func TestUploadNeedsGrowing(t *testing.T) {
	for _, tt := range []struct {
		name                     string
		created, current, wanted uint64
		grow, fails              bool
	}{
		{name: "image is smaller", created: 5, current: 1, wanted: 5, grow: true},
		{name: "same size", created: 5, current: 5, wanted: 5},
		{name: "pool rounded the size up", created: 8, current: 8, wanted: 5},
		{name: "image is larger", created: 5, current: 9, wanted: 5, fails: true},
	} {
		grow, err := uploadNeedsGrowing(tt.created, tt.current, tt.wanted)
		if grow != tt.grow || (err != nil) != tt.fails {
			t.Errorf("%s: %v, %v", tt.name, grow, err)
		}
	}
}

func TestAccVolumeResource_uploadCapacity(t *testing.T) {
	const qcow2 = `target = { format = { type = "qcow2" } }`
	for name, tt := range map[string]struct {
		target, capacity, source string
		want                     uint64
		err                      string
	}{
		"unit":               {qcow2, "capacity = 2\n capacity_unit = \"GiB\"", "", 2 << 30, ""},
		"lowercase unit":     {qcow2, "capacity = 2\n capacity_unit = \"gib\"", "", 2 << 30, ""},
		"bytes":              {qcow2, "capacity = 2147483648", "", 2 << 30, ""},
		"same size":          {qcow2, "capacity = 1\n capacity_unit = \"GiB\"", "", 1 << 30, ""},
		"no format":          {"", "capacity = 2147483648", "", 2 << 30, ""},
		"no capacity":        {qcow2, "", "", 1 << 30, ""},
		"smaller than image": {qcow2, "capacity = 536870912", "", 0, `size\s+of\s+1073741824\s+bytes`},
		"only a unit, image": {"", `capacity_unit = "MiB"`, "", 1 << 30, ""},
		"only a unit":        {"", `capacity_unit = "KiB"`, "raw", 1 << 20, ""},
		"unknown unit":       {qcow2, "capacity = 2\n capacity_unit = \"XiB\"", "", 0, `unknown\s+unit`},
	} {
		t.Run(name, func(t *testing.T) {
			url := "libvirt_volume.image.path"
			if tt.source == "raw" {
				source := filepath.Join(t.TempDir(), "source.img")
				if err := os.WriteFile(source, bytes.Repeat([]byte("data"), 1<<18), 0o644); err != nil {
					t.Fatal(err)
				}
				url = fmt.Sprintf("%q", source)
			}
			step := resource.TestStep{Config: testAccVolumeResourceConfigUploadCapacity(t.TempDir(), tt.target, tt.capacity, url)}
			if tt.err != "" {
				step.ExpectError = regexp.MustCompile(tt.err)
			} else {
				step.Check = testAccCheckVolumeOnHost(tt.want, nil)
			}
			resource.Test(t, resource.TestCase{
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps:                    []resource.TestStep{step},
			})
		})
	}
}

// Without a format an uploaded image must not get its full size reserved:
// growing it then fails on ext4. Raw content and a configured allocation do.
func TestAccVolumeResource_uploadAllocation(t *testing.T) {
	raw := filepath.Join(t.TempDir(), "source.img")
	if err := os.WriteFile(raw, bytes.Repeat([]byte("data"), 1<<18), 0o644); err != nil {
		t.Fatal(err)
	}
	const image = "libvirt_volume.image.path"
	for name, tt := range map[string]struct {
		sizes, url               string
		capacity, atLeast, below uint64
	}{
		"image":                 {"capacity = 2147483648", image, 2 << 30, 0, 1 << 30},
		"image with allocation": {"capacity = 2147483648\n allocation = 1073741824", image, 2 << 30, 1 << 30, 2 << 30},
		"raw":                   {"capacity = 16777216", fmt.Sprintf("%q", raw), 16 << 20, 16 << 20, 32 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				PreCheck:                 func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: testAccVolumeResourceConfigUploadCapacity(t.TempDir(), "", tt.sizes, tt.url),
					Check: resource.ComposeTestCheckFunc(
						testAccCheckVolumeOnHost(tt.capacity, nil),
						testAccCheckVolumeAllocation(tt.atLeast, tt.below),
					),
				}},
			})
		})
	}
}

func TestIsQcow2(t *testing.T) {
	for content, want := range map[string]bool{"QFI\xfb and more": true, "raw content": false, "QF": false, "": false} {
		stream := &URLStream{Reader: io.NopCloser(strings.NewReader(content))}
		got, err := stream.isQcow2()
		if err != nil || got != want {
			t.Errorf("%q: %v, %v", content, got, err)
		}
		if all, err := io.ReadAll(stream.Reader); err != nil || string(all) != content {
			t.Errorf("%q: read %q, %v afterwards", content, all, err)
		}
	}
}

// The image is an empty qcow2 volume of 1 GiB.
func testAccVolumeResourceConfigUploadCapacity(poolPath, target, capacity, url string) string {
	return fmt.Sprintf(`
resource "libvirt_pool" "test" {
  name = "test-pool-upload-capacity"
  type = "dir"
  target = {
    path = %[1]q
  }
}

resource "libvirt_volume" "image" {
  name          = "test-image"
  pool          = libvirt_pool.test.name
  capacity      = 1
  capacity_unit = "gib"
  target = {
    format      = { type = "qcow2" }
    permissions = { mode = "0644" }
  }
}

resource "libvirt_volume" "test" {
  name = "test-upload-capacity"
  pool = libvirt_pool.test.name
  %[2]s
  %[3]s
  create = { content = { url = %[4]s } }
}
`, poolPath, target, capacity, url)
}

func TestAccVolumeResource_uploadWithOnlyUnit(t *testing.T) {
	poolPath := t.TempDir()
	source := filepath.Join(t.TempDir(), "source.img")
	content := bytes.Repeat([]byte("data"), 1<<18)
	if err := os.WriteFile(source, content, 0o644); err != nil {
		t.Fatal(err)
	}
	config := func(capacity string) string {
		return testAccVolumeResourceConfigUploadCapacity(poolPath, "", capacity, fmt.Sprintf("%q", source))
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config(`capacity_unit = "GiB"`), ExpectError: regexp.MustCompile(`cannot\s+be\s+written\s+in`)},
			{
				Config: config(`capacity_unit = "KiB"`),
				Check: resource.ComposeTestCheckFunc(
					testAccCheckVolumeOnHost(1<<20, content),
					resource.TestCheckResourceAttr("libvirt_volume.test", "capacity", "1024"),
				),
			},
			{
				Config:           config("capacity = 2\n capacity_unit = \"MiB\""),
				ConfigPlanChecks: volumeAction(plancheck.ResourceActionUpdate),
				Check:            testAccCheckVolumeOnHost(2<<20, content),
			},
		},
	})
}
