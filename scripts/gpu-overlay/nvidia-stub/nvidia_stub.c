// SPDX-License-Identifier: GPL-2.0
/*
 * nvidia: dc-twin's stand-in for NVIDIA's kernel driver in a `vm` host's guest (D93). It binds
 * the twin's GPU functions (QEMU's dctwin-gpu: NVIDIA's vendor ID, a 3D or VGA controller) under
 * the driver name "nvidia", so the guest's PCI tree reads as a host whose driver is loaded: sysfs
 * driver links, lspci -k, lsmod and /sys/module/nvidia/version, and udev's driver match (NICo's
 * scout counts devices with vendor 0x10de and driver nvidia before it runs nvidia-smi). It
 * touches no BAR, maps nothing and creates no device node: what NVML reports is Mokka's.
 */
#include <linux/module.h>
#include <linux/pci.h>

#ifndef NV_STUB_VERSION
#define NV_STUB_VERSION "0"
#endif

static const struct pci_device_id nv_stub_ids[] = {
	{ .vendor = PCI_VENDOR_ID_NVIDIA, .device = PCI_ANY_ID, .subvendor = PCI_ANY_ID, .subdevice = PCI_ANY_ID,
	  .class = PCI_CLASS_DISPLAY_3D << 8, .class_mask = 0xffff00 },
	{ .vendor = PCI_VENDOR_ID_NVIDIA, .device = PCI_ANY_ID, .subvendor = PCI_ANY_ID, .subdevice = PCI_ANY_ID,
	  .class = PCI_CLASS_DISPLAY_VGA << 8, .class_mask = 0xffff00 },
	{ }
};
MODULE_DEVICE_TABLE(pci, nv_stub_ids);

static int nv_stub_probe(struct pci_dev *pdev, const struct pci_device_id *id)
{
	dev_info(&pdev->dev, "dc-twin GPU %04x:%04x bound by the twin's stand-in driver (nothing executes on it)\n",
		 pdev->vendor, pdev->device);
	return 0;
}

static void nv_stub_remove(struct pci_dev *pdev)
{
}

static struct pci_driver nv_stub_driver = {
	.name = "nvidia",
	.id_table = nv_stub_ids,
	.probe = nv_stub_probe,
	.remove = nv_stub_remove,
};
module_pci_driver(nv_stub_driver);

MODULE_LICENSE("GPL");
MODULE_VERSION(NV_STUB_VERSION);
MODULE_DESCRIPTION("dc-twin stand-in for the NVIDIA driver: binds modelled GPU functions, drives nothing");
