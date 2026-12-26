// SPDX-License-Identifier: GPL-2.0
/*
 * mlx5_core: dc-twin's stand-in for NVIDIA's ConnectX driver in a `vm` host's guest (D106). It
 * binds the twin's HCA functions (QEMU's dctwin-gpu with Mellanox's vendor ID and the InfiniBand
 * controller class) under the driver name "mlx5_core" and registers each with the kernel's RDMA
 * core as mlx5_<n>, one InfiniBand port each, so ibstat, ibv_devices, /sys/class/infiniband and
 * lspci -k read as a host's: its node and port GUID (the function's PCIe serial number), and the
 * port's state, LID, SM LID and rate, which dctwin-ib writes to the function's dctwin_ib
 * attribute from the twin's fw_cfg at boot.
 *
 * Nothing executes on it: no queue pair, completion queue or memory region can be made (verbs
 * answer EOPNOTSUPP), and the port has no management datagram service, so no subnet manager or
 * umad client sees it. It touches no BAR.
 */
#include <linux/module.h>
#include <linux/pci.h>
#include <linux/version.h>
#include <linux/string.h>
#include <rdma/ib_verbs.h>

#if LINUX_VERSION_CODE < KERNEL_VERSION(5, 15, 0)
#error "the dc-twin mlx5 stand-in needs Linux 5.15 or later"
#endif

#ifndef MLX5_STUB_VERSION
#define MLX5_STUB_VERSION "0"
#endif

#define PCI_VENDOR_ID_MELLANOX_STUB 0x15b3
#define PCI_CLASS_IB_CONTROLLER 0x0207 /* network controller: InfiniBand */

struct stub_dev {
	struct ib_device ib;
	struct pci_dev *pdev;
	struct mutex lock;
	u64 guid, sys_guid;
	u32 lid, sm_lid;
	u8 state, phys_state;
	u32 rate;
	char hca_type[16];
	char fw[32];
};

struct stub_pd { struct ib_pd ibpd; };
struct stub_cq { struct ib_cq ibcq; };
struct stub_qp { struct ib_qp ibqp; };

static struct stub_dev *to_stub(struct ib_device *ib) { return container_of(ib, struct stub_dev, ib); }

static int stub_query_device(struct ib_device *ib, struct ib_device_attr *a, struct ib_udata *udata)
{
	struct stub_dev *d = to_stub(ib);

	memset(a, 0, sizeof(*a));
	a->fw_ver = 0;
	a->sys_image_guid = cpu_to_be64(d->sys_guid);
	a->vendor_id = PCI_VENDOR_ID_MELLANOX_STUB;
	a->vendor_part_id = d->pdev->device;
	a->hw_ver = d->pdev->revision;
	a->max_mr_size = ~0ull;
	a->page_size_cap = PAGE_SIZE;
	a->max_pkeys = 1;
	return 0;
}

/* the port's rate as InfiniBand names it: 4x lanes of the generation that gives the rate */
static void stub_speed(u32 rate, u16 *speed, u8 *width)
{
	*width = IB_WIDTH_4X;
	switch (rate) {
#if LINUX_VERSION_CODE >= KERNEL_VERSION(6, 7, 0)
	case 800: *speed = IB_SPEED_XDR; break;
#endif
	case 400: *speed = IB_SPEED_NDR; break;
	case 200: *speed = IB_SPEED_HDR; break;
	case 100: *speed = IB_SPEED_EDR; break;
	default: *speed = IB_SPEED_NDR; break;
	}
}

static int stub_query_port(struct ib_device *ib, u32 port, struct ib_port_attr *a)
{
	struct stub_dev *d = to_stub(ib);
	u16 speed;
	u8 width;

	if (port != 1)
		return -EINVAL;
	mutex_lock(&d->lock);
	a->state = d->state;
	a->phys_state = d->phys_state;
	a->lid = d->lid;
	a->sm_lid = d->sm_lid;
	stub_speed(d->rate, &speed, &width);
	mutex_unlock(&d->lock);
	a->active_speed = speed;
	a->active_width = width;
	a->max_mtu = IB_MTU_4096;
	a->active_mtu = d->state == IB_PORT_ACTIVE ? IB_MTU_4096 : IB_MTU_256;
	a->lmc = 0;
	a->sm_sl = 0;
	a->max_msg_sz = 0x40000000;
	a->pkey_tbl_len = 1;
	a->gid_tbl_len = 1;
	a->port_cap_flags = IB_UVERBS_PCF_CM_SUP | IB_UVERBS_PCF_DEVICE_MGMT_SUP | IB_UVERBS_PCF_VENDOR_CLASS_SUP |
			    IB_UVERBS_PCF_CAP_MASK_NOTICE_SUP | IB_UVERBS_PCF_CLIENT_REG_SUP;
	return 0;
}

static int stub_port_immutable(struct ib_device *ib, u32 port, struct ib_port_immutable *im)
{
	/* InfiniBand, with no management datagram service: no MAD agent, umad, CM or IPoIB binds it */
	im->core_cap_flags = RDMA_CORE_CAP_PROT_IB;
	im->pkey_tbl_len = 1;
	im->gid_tbl_len = 1;
	im->max_mad_size = 0;
	return 0;
}

static int stub_query_pkey(struct ib_device *ib, u32 port, u16 index, u16 *pkey)
{
	if (index > 0)
		return -EINVAL;
	*pkey = 0xffff;
	return 0;
}

static int stub_query_gid(struct ib_device *ib, u32 port, int index, union ib_gid *gid)
{
	struct stub_dev *d = to_stub(ib);

	if (index > 0)
		return -EINVAL;
	gid->global.subnet_prefix = cpu_to_be64(0xfe80000000000000ull);
	gid->global.interface_id = cpu_to_be64(d->guid);
	return 0;
}

static void stub_fw_str(struct ib_device *ib, char *str)
{
	struct stub_dev *d = to_stub(ib);

	mutex_lock(&d->lock);
	strscpy(str, d->fw, IB_FW_VERSION_NAME_MAX);
	mutex_unlock(&d->lock);
}

/* the verbs that would move data: none is offered */
static int stub_alloc_pd(struct ib_pd *pd, struct ib_udata *udata) { return -EOPNOTSUPP; }
static int stub_dealloc_pd(struct ib_pd *pd, struct ib_udata *udata) { return 0; }
#if LINUX_VERSION_CODE >= KERNEL_VERSION(6, 11, 0)
static int stub_create_cq(struct ib_cq *cq, const struct ib_cq_init_attr *attr, struct uverbs_attr_bundle *attrs) { return -EOPNOTSUPP; }
#else
static int stub_create_cq(struct ib_cq *cq, const struct ib_cq_init_attr *attr, struct ib_udata *udata) { return -EOPNOTSUPP; }
#endif
static int stub_destroy_cq(struct ib_cq *cq, struct ib_udata *udata) { return 0; }
static int stub_poll_cq(struct ib_cq *cq, int n, struct ib_wc *wc) { return 0; }
static int stub_req_notify_cq(struct ib_cq *cq, enum ib_cq_notify_flags f) { return 0; }
static int stub_create_qp(struct ib_qp *qp, struct ib_qp_init_attr *attr, struct ib_udata *udata) { return -EOPNOTSUPP; }
static int stub_modify_qp(struct ib_qp *qp, struct ib_qp_attr *attr, int mask, struct ib_udata *udata) { return -EOPNOTSUPP; }
static int stub_destroy_qp(struct ib_qp *qp, struct ib_udata *udata) { return 0; }
static int stub_post_send(struct ib_qp *qp, const struct ib_send_wr *wr, const struct ib_send_wr **bad) { *bad = wr; return -EOPNOTSUPP; }
static int stub_post_recv(struct ib_qp *qp, const struct ib_recv_wr *wr, const struct ib_recv_wr **bad) { *bad = wr; return -EOPNOTSUPP; }
static struct ib_mr *stub_get_dma_mr(struct ib_pd *pd, int access) { return ERR_PTR(-EOPNOTSUPP); }
static struct ib_mr *stub_reg_user_mr(struct ib_pd *pd, u64 start, u64 len, u64 virt, int access,
#if LINUX_VERSION_CODE >= KERNEL_VERSION(6, 17, 0)
				      struct ib_dmah *dmah,
#endif
				      struct ib_udata *udata) { return ERR_PTR(-EOPNOTSUPP); }
static int stub_dereg_mr(struct ib_mr *mr, struct ib_udata *udata) { return 0; }

/* mlx5's device attributes that ibstat and ibv_devinfo read */
static ssize_t hca_type_show(struct device *dev, struct device_attribute *attr, char *buf)
{
	struct stub_dev *d = to_stub(container_of(dev, struct ib_device, dev));

	return sysfs_emit(buf, "%s\n", d->hca_type);
}
static DEVICE_ATTR_RO(hca_type);

static ssize_t hw_rev_show(struct device *dev, struct device_attribute *attr, char *buf)
{
	struct stub_dev *d = to_stub(container_of(dev, struct ib_device, dev));

	return sysfs_emit(buf, "%x\n", d->pdev->revision);
}
static DEVICE_ATTR_RO(hw_rev);

static ssize_t board_id_show(struct device *dev, struct device_attribute *attr, char *buf)
{
	return sysfs_emit(buf, "MT_0000000838\n");
}
static DEVICE_ATTR_RO(board_id);

static struct attribute *stub_attrs[] = { &dev_attr_hca_type.attr, &dev_attr_hw_rev.attr, &dev_attr_board_id.attr, NULL };
static const struct attribute_group stub_attr_group = { .attrs = stub_attrs };

static const struct ib_device_ops stub_ops = {
	.owner = THIS_MODULE,
	.driver_id = RDMA_DRIVER_UNKNOWN,
	.uverbs_abi_ver = 1,
	.query_device = stub_query_device,
	.query_port = stub_query_port,
	.get_port_immutable = stub_port_immutable,
	.query_pkey = stub_query_pkey,
	.query_gid = stub_query_gid,
	.get_dev_fw_str = stub_fw_str,
	.alloc_pd = stub_alloc_pd,
	.dealloc_pd = stub_dealloc_pd,
	.create_cq = stub_create_cq,
	.destroy_cq = stub_destroy_cq,
	.poll_cq = stub_poll_cq,
	.req_notify_cq = stub_req_notify_cq,
	.create_qp = stub_create_qp,
	.modify_qp = stub_modify_qp,
	.destroy_qp = stub_destroy_qp,
	.post_send = stub_post_send,
	.post_recv = stub_post_recv,
	.get_dma_mr = stub_get_dma_mr,
	.reg_user_mr = stub_reg_user_mr,
	.dereg_mr = stub_dereg_mr,
	.device_group = &stub_attr_group,
	INIT_RDMA_OBJ_SIZE(ib_pd, stub_pd, ibpd),
	INIT_RDMA_OBJ_SIZE(ib_cq, stub_cq, ibcq),
	INIT_RDMA_OBJ_SIZE(ib_qp, stub_qp, ibqp),
};

/*
 * dctwin_ib, on the PCI function: what the twin says of the port, written by dctwin-ib from
 * fw_cfg as one line of key=value words (lid, sm_lid, state, phys_state, rate, hca_type, fw,
 * sys_guid; others ignored). Reading it gives the port as it now stands.
 */
static ssize_t dctwin_ib_show(struct device *dev, struct device_attribute *attr, char *buf)
{
	struct stub_dev *d = pci_get_drvdata(to_pci_dev(dev));
	ssize_t n;

	mutex_lock(&d->lock);
	n = sysfs_emit(buf, "guid=0x%016llx sys_guid=0x%016llx lid=%u sm_lid=%u state=%u phys_state=%u rate=%u hca_type=%s fw=%s\n",
		       d->guid, d->sys_guid, d->lid, d->sm_lid, d->state, d->phys_state, d->rate, d->hca_type, d->fw);
	mutex_unlock(&d->lock);
	return n;
}

static ssize_t dctwin_ib_store(struct device *dev, struct device_attribute *attr, const char *buf, size_t count)
{
	struct stub_dev *d = pci_get_drvdata(to_pci_dev(dev));
	char *s, *orig, *w;
	bool was_active, now_active;

	orig = s = kstrndup(buf, count, GFP_KERNEL);
	if (!s)
		return -ENOMEM;
	mutex_lock(&d->lock);
	was_active = d->state == IB_PORT_ACTIVE;
	while ((w = strsep(&s, " \t\n")) != NULL) {
		char *v = strchr(w, '=');
		unsigned long long x;

		if (!v)
			continue;
		*v++ = 0;
		if (!strcmp(w, "hca_type")) {
			strscpy(d->hca_type, v, sizeof(d->hca_type));
		} else if (!strcmp(w, "fw")) {
			strscpy(d->fw, v, sizeof(d->fw));
		} else if (!kstrtoull(v, 0, &x)) {
			if (!strcmp(w, "lid"))
				d->lid = x;
			else if (!strcmp(w, "sm_lid"))
				d->sm_lid = x;
			else if (!strcmp(w, "state") && x >= IB_PORT_DOWN && x <= IB_PORT_ACTIVE_DEFER)
				d->state = x;
			else if (!strcmp(w, "phys_state"))
				d->phys_state = x;
			else if (!strcmp(w, "rate"))
				d->rate = x;
			else if (!strcmp(w, "sys_guid")) {
				/* the core keeps the device's attributes from registration */
				d->sys_guid = x;
				d->ib.attrs.sys_image_guid = cpu_to_be64(x);
			}
		}
	}
	now_active = d->state == IB_PORT_ACTIVE;
	mutex_unlock(&d->lock);
	kfree(orig);
	if (was_active != now_active) {
		struct ib_event ev = { .device = &d->ib, .element.port_num = 1,
				       .event = now_active ? IB_EVENT_PORT_ACTIVE : IB_EVENT_PORT_ERR };
		ib_dispatch_event(&ev);
	}
	return count;
}
static DEVICE_ATTR_RW(dctwin_ib);

static int stub_probe(struct pci_dev *pdev, const struct pci_device_id *id)
{
	struct stub_dev *d;
	u64 dsn;
	int err;

	d = ib_alloc_device(stub_dev, ib);
	if (!d)
		return -ENOMEM;
	d->pdev = pdev;
	mutex_init(&d->lock);
	dsn = pci_get_dsn(pdev);
	d->guid = d->sys_guid = dsn;
	/* until dctwin-ib says otherwise: a port polling for its link, as at a driver load */
	d->state = IB_PORT_DOWN;
	d->phys_state = 2; /* Polling */
	d->rate = 400;
	strscpy(d->hca_type, "MT4129", sizeof(d->hca_type));
	strscpy(d->fw, "28.43.1014", sizeof(d->fw));
	d->ib.node_type = RDMA_NODE_IB_CA;
	d->ib.phys_port_cnt = 1;
	d->ib.num_comp_vectors = 1;
	d->ib.node_guid = cpu_to_be64(dsn);
	d->ib.dev.parent = &pdev->dev;
	strscpy(d->ib.node_desc, "dc-twin HCA", sizeof(d->ib.node_desc));
	ib_set_device_ops(&d->ib, &stub_ops);
	pci_set_drvdata(pdev, d);
	err = ib_register_device(&d->ib, "mlx5_%d", &pdev->dev);
	if (err) {
		ib_dealloc_device(&d->ib);
		return err;
	}
	err = device_create_file(&pdev->dev, &dev_attr_dctwin_ib);
	if (err) {
		ib_unregister_device(&d->ib);
		ib_dealloc_device(&d->ib);
		return err;
	}
	dev_info(&pdev->dev, "dc-twin HCA %04x:%04x registered as %s, GUID %016llx (no data path)\n",
		 pdev->vendor, pdev->device, dev_name(&d->ib.dev), dsn);
	return 0;
}

static void stub_remove(struct pci_dev *pdev)
{
	struct stub_dev *d = pci_get_drvdata(pdev);

	device_remove_file(&pdev->dev, &dev_attr_dctwin_ib);
	ib_unregister_device(&d->ib);
	ib_dealloc_device(&d->ib);
}

static const struct pci_device_id stub_ids[] = {
	{ .vendor = PCI_VENDOR_ID_MELLANOX_STUB, .device = PCI_ANY_ID, .subvendor = PCI_ANY_ID, .subdevice = PCI_ANY_ID,
	  .class = PCI_CLASS_IB_CONTROLLER << 8, .class_mask = 0xffff00 },
	{ }
};
MODULE_DEVICE_TABLE(pci, stub_ids);

static struct pci_driver stub_driver = {
	.name = "mlx5_core",
	.id_table = stub_ids,
	.probe = stub_probe,
	.remove = stub_remove,
};
module_pci_driver(stub_driver);

MODULE_LICENSE("GPL");
MODULE_VERSION(MLX5_STUB_VERSION);
MODULE_DESCRIPTION("dc-twin stand-in for mlx5_core: registers modelled ConnectX ports as RDMA devices, moves no data");
