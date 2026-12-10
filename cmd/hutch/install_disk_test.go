package main

import (
	"errors"
	"strings"
	"testing"
)

// Lines as the probe's lsblk -nrpbo NAME,TYPE,FSTYPE,SIZE,PKNAME,RM,TRAN,MODEL prints them.
const (
	osDisk    = `/dev/sda disk  32212254720  0 sata Virtual\x20Disk`
	osPart    = `/dev/sda1 part ext4 32211206144 /dev/sda 0  `
	dataDisk  = `/dev/sdc disk  137438953472  0 sata Virtual\x20Disk`
	floppy    = `/dev/fd0 disk  4096  1  `
	usbStick  = `/dev/sdd disk  64424509440  1 usb SanDisk\x20Ultra`
	tinyDisk  = `/dev/vdb disk  1073741824  0  `
	zram      = `/dev/zram0 disk  34359738368  0  `
	azureNVMe = `/dev/nvme1n1 disk  236223201280  0 nvme Microsoft\x20NVMe\x20Direct\x20Disk\x20v2`
	awsStore  = `/dev/nvme1n1 disk  236223201280  0 nvme Amazon\x20EC2\x20NVMe\x20Instance\x20Storage`
	awsEBS    = `/dev/nvme2n1 disk  107374182400  0 nvme Amazon\x20Elastic\x20Block\x20Store`
	gcpNVMe   = `/dev/nvme0n2 disk  402653184000  0 nvme nvme_card`
	gcpPD     = `/dev/nvme0n3 disk  107374182400  0 nvme nvme_card-pd`
	gcpSCSI   = `/dev/sdb disk  402653184000  0  EphemeralDisk`
	azureRes  = `/dev/sdb disk  68719476736  0  Virtual\x20Disk`
)

func diskNames(ds []blankDisk) (all, ephemeral []string) {
	for _, d := range ds {
		all = append(all, d.name)
		if d.ephemeral {
			ephemeral = append(ephemeral, d.name)
		}
	}
	return all, ephemeral
}

func TestBlankDisks(t *testing.T) {
	cases := []struct {
		name            string
		blocks, eph     []string
		want, ephemeral string
	}{
		{"skips floppy, removable, small and zram", []string{osDisk, osPart, floppy, usbStick, tinyDisk, zram, dataDisk}, nil, "/dev/sdc", ""},
		{"azure NVMe direct disk", []string{osDisk, osPart, azureNVMe}, nil, "/dev/nvme1n1", "/dev/nvme1n1"},
		{"azure resource disk by link", []string{osDisk, osPart, azureRes, dataDisk}, []string{"/dev/sdb"}, "/dev/sdb /dev/sdc", "/dev/sdb"},
		{"aws instance store, not EBS", []string{osDisk, osPart, awsStore, awsEBS}, nil, "/dev/nvme1n1 /dev/nvme2n1", "/dev/nvme1n1"},
		{"gcp local NVMe, not a persistent disk", []string{osDisk, osPart, gcpNVMe, gcpPD}, nil, "/dev/nvme0n2 /dev/nvme0n3", "/dev/nvme0n2"},
		{"gcp local SCSI SSD", []string{osDisk, osPart, gcpSCSI}, nil, "/dev/sdb", "/dev/sdb"},
		{"gcp local SSD by link", []string{osDisk, osPart, `/dev/nvme0n2 disk  402653184000  0 nvme `}, []string{"/dev/nvme0n2"}, "/dev/nvme0n2", "/dev/nvme0n2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			all, eph := diskNames(probe{blocks: c.blocks, ephemeral: c.eph}.blankDisks())
			if strings.Join(all, " ") != c.want || strings.Join(eph, " ") != c.ephemeral {
				t.Fatalf("blank %v, ephemeral %v; want %q, %q", all, eph, c.want, c.ephemeral)
			}
		})
	}
}

// With no --disk, setup never picks a temporary disk; naming one needs a
// confirmation --yes doesn't give (and tests have no terminal to give it).
func TestPlanStorageEphemeral(t *testing.T) {
	values := map[string]string{"root_free_kb": "104857600"} // 100 GB
	for _, blk := range []string{azureNVMe, awsStore, gcpNVMe, gcpSCSI} {
		p := probe{values: values, blocks: []string{osDisk, osPart, blk}}
		st, err := planStorage(p, "", 0, true)
		if err != nil || st.disk != "" || st.imageSize == 0 {
			t.Errorf("%s with no --disk: %+v, %v; want an image file", blk, st, err)
		}
		d := strings.Fields(blk)[0]
		if st, err := planStorage(p, d, 0, true); err == nil {
			t.Errorf("--disk %s --yes = %+v; want it to need a confirmation", d, st)
		}
	}
	p := probe{values: values, blocks: []string{osDisk, osPart, azureNVMe, dataDisk}}
	if st, err := planStorage(p, "", 0, true); err != nil || st.disk != "/dev/sdc" {
		t.Errorf("a lasting disk next to a temporary one: %+v, %v", st, err)
	}
	if st, err := planStorage(probe{values: values, blocks: []string{floppy}}, "/dev/fd0", 0, true); err == nil {
		t.Errorf("--disk /dev/fd0 = %+v; want refused", st)
	}
}

func TestStepFailureSaysWhatFailed(t *testing.T) {
	err := step("formatted /dev/fd0 as XFS, mounted at /var/lib/hutch", "formatting /dev/fd0 as XFS and mounting it at /var/lib/hutch", errors.New("exit status 1"))
	if err == nil || err.Error() != "formatting /dev/fd0 as XFS and mounting it at /var/lib/hutch failed: exit status 1" {
		t.Fatalf("step error = %v", err)
	}
}
