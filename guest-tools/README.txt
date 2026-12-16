geforce-sriov guest tools
=========================

This disc sets up the NVIDIA vGPU guest driver of a geforce-sriov guest: it installs NVIDIA's guest driver when the
guest has none, writes the guest setting the driver needs and applies the byte patches of the supported driver
versions (driver-rows.tsv).

The tools run once and leave nothing running: they install no service, scheduled task, timer, udev rule or startup
entry. Run them again after:
 - a reinstall or an update of NVIDIA's guest driver,
 - on Windows, a change of the VM's PCI layout (another VF, another GPU, another attach form, or a change to other
   VM hardware that moves the vGPU to another slot): Windows then sees a new device that does not have the setting,
 - on Linux, a kernel update when dkms was not installed with the driver: the tools install the driver again so its
   kernel module is built for the new kernel.

The nvidia folder
-----------------
The disc built on your host by geforce-sriov setup has an nvidia folder with NVIDIA's guest drivers, taken from the
NVIDIA vGPU software download you gave setup (your own NVIDIA files; geforce-sriov does not ship them):
    nvidia/linux/NVIDIA-Linux-x86_64-<version>-grid.run
    nvidia/windows/<version>_grid_win..._international.exe
    nvidia/MANIFEST           one line per driver: linux or windows, the version, the SHA-256
The tools use a driver from this folder only when its SHA-256 matches MANIFEST, and they look for NVIDIA's installer
nowhere else. The disc of the release has no nvidia folder: install NVIDIA's guest driver yourself, then run the tools.
On Linux, install NVIDIA's proprietary kernel module:
    sh NVIDIA-Linux-x86_64-<version>-grid.run --dkms --kernel-module-type=proprietary
NVIDIA's installer otherwise picks its open kernel module, which cannot work with this host.

Windows
-------
Double-click install.cmd. It asks for administrator rights, then asks before each change:
    [y]es / [n]o / [a]ll      (a = yes to this and every remaining step)
Before each question it says what the step changes, what problem it solves and what stops working if you
skip it. At the end it prints a summary: what was done, what was skipped, and whether a restart is needed.

The steps:
 1. NVIDIA's guest driver.
    - No NVIDIA driver installed: the driver in nvidia\windows is installed ("Install NVIDIA's guest driver <version>
      from this disc now? [Y/n]"). NVIDIA's installer runs with -s -n. If it fails, install.cmd stops with its exit
      code. Without a driver on this disc, install NVIDIA's guest driver yourself, then run install.cmd again.
    - An NVIDIA driver installed and a driver on this disc: one question, [r]eplace, [p]atch or [s]kip.
      Replace (the default when the versions differ) puts the saved original files back, removes the installed
      driver and installs the one on this disc. Patch (the default when they are equal) changes the installed
      driver's files. Skip leaves the installed driver as it is. No question when the versions are equal and the
      files are already patched. /existing:patch or /existing:replace chooses without a question.
 2. Every driver file is checked before anything changes. A file that does not match the expected binary pattern
    (as in a newer driver build) is skipped with a warning and stays as NVIDIA shipped it; the other files are
    still patched. When a file holds that code but not the bytes this release expects, install.cmd names each such
    file with the reason, changes nothing (also not the setting) and exits with code 1.
 3. The driver setting: RMSetVgpuGspPluginOffloadMode=0 (a DWORD that the NVIDIA vGPU driver needs on Ada and
    Blackwell; without it the adapter shows Code 43) in HKLM\SYSTEM\CurrentControlSet\Services\nvlddmkm and in the
    display class key of every NVIDIA display device Windows knows, also of devices that are not present now (so a VM
    that goes back to an earlier PCI slot finds it). The present adapters are restarted. It works while the adapter
    shows Code 43. A device that Windows creates later (a new PCI layout) has its own new key: run install.cmd again
    then.
    On an Ampere-only guest, NVIDIA's stock guest driver needs no guest patches, so steps 3 and 4 are skipped while
    Fast Startup disable and the Windows Update driver-install block still run; pass /forcepatch (or -ForcePatch to
    install.ps1 and driver-setting.ps1) to apply them anyway.
    On a Blackwell vGPU whose driver is NVIDIA's 21.x vGPU driver (62x.xx, nvgridsw.inf) the tools also keep
    hardware-accelerated GPU scheduling enabled for the whole guest (enabling DLSS Frame Generation and stable Windows 11
    desktop rendering when paired with a 0.6.4+ host's GB20x GFXP preemption fix and VF BAR0 HWS responder):
    HwSchMode=2 in HKLM\SYSTEM\CurrentControlSet\Control\GraphicsDrivers (for both standard and MIG-backed profiles).
    The value found is saved first (%ProgramData%\geforce-sriov\hags.xml) and read back. HwSchMode applies to every
    adapter. Restart Windows after the change. Uninstall puts the previous value back unless you changed it since.
    Upgrading from 0.6.0-0.6.4 guest tools also restores any previously tool-managed RmDisableVgpuHwsBypass=1 value
    (leaving user-edited values untouched).
 4. The driver files listed for your driver version in driver-rows.tsv (nvxdapix.dll), one question for the set
    (skipped on Ampere-only guests unless /forcepatch or -ForcePatch is given):
    a few bytes of each file are patched so that the guest's NVIDIA components work with this host's configuration
    record. The original is saved first. A driver version that has no row is not recognized: a warning says the
    guest tools have nothing to apply, no file changes and the exit code is 0. A driver version whose files need no change (the 62x drivers: a row
    with the pattern - in driver-rows.tsv) is supported: the summary says "needs no change" and the exit code is 0.
    The files are taken from the active driver package in the driver store.
 5. Windows Fast Startup, asked only when hibernation and Fast Startup are both on: powercfg /h off, which turns
    off Fast Startup and hibernation. The Proxmox VE wiki lists Fast Startup as a known issue: after a Fast
    Startup shutdown the next start fails with a blue screen and the vGPU is disabled. The change is recorded;
    uninstall turns hibernation on again (powercfg /h on). When either is off, Fast Startup cannot act, and the
    tools leave this step out.
 6. Driver installs for the NVIDIA vGPU device, asked ("Block driver installs for the NVIDIA vGPU device? [Y/n]"):
    Windows Update can replace NVIDIA's guest driver with another build and undo these changes. The tools block
    driver installs for this device only, with Windows' device installation restriction by hardware ID (the Group
    Policy "Prevent installation of devices that match any of these device IDs"): DenyDeviceIDs=1 and
    DenyDeviceIDsRetroactive=0 in HKLM\SOFTWARE\Policies\Microsoft\Windows\DeviceInstall\Restrictions, and the
    device's hardware IDs under its DenyDeviceIDs subkey. The installed driver stays; other devices are not
    affected. When DenyDeviceIDsRetroactive is already 1 (your own setting, which also applies the restriction to
    installed devices and would remove the driver), the tools set no block and the summary says so. Microsoft
    documents this policy for Windows Pro, Enterprise and Education; it does not document it for Windows Home, and
    the tools set it there all the same. The tools lift the block before they install or replace the driver, and
    when a new NVIDIA device has no driver (a new PCI layout), and set it again; a run that ends before that says
    the block is lifted. install.cmd /allowdriverupdates leaves it out and lifts the tools' block; uninstall.cmd
    lifts it. Both remove only what the tools added (recorded in %ProgramData%\geforce-sriov\driver-install-block),
    put back a policy value only while it still holds what the tools wrote, then remove the policy keys the tools
    created once they are empty (a key you had stays).

A second run changes nothing. No questions, no pause, the exit code is the result (0 done, 1 failed, 2 wrong usage,
or the exit code of NVIDIA's installer when it fails):
    install.cmd /yes
With /yes the driver on this disc is installed and driver installs for the vGPU device are blocked; add
/allowdriverupdates to leave that block out, or /forcepatch (install.ps1 -ForcePatch) to apply guest patches on an
Ampere-only guest anyway.

uninstall.cmd (or install.cmd /uninstall, with /yes for no questions) asks "Remove NVIDIA's guest driver too?
[Y/n]": yes removes the driver, also one you installed yourself; no keeps it as NVIDIA shipped it, and the GPU stops
working in this VM until you run install.cmd again. It lifts the tools' block on driver installs for the vGPU device,
puts the saved driver files back, offers to remove the driver setting from every key it was written to (the adapter
then shows Code 43), offers to put back the scheduling values the tools set (each unless you changed it since), turns
hibernation on again when the tools turned it off, and then removes NVIDIA's driver. /yes removes the driver unless
/keepdriver is given. Restart Windows afterwards.

To check, run in an administrator PowerShell from this disc:
    powershell -NoProfile -ExecutionPolicy Bypass -File windows\driver-setting.ps1 status
Every NVIDIA adapter must show status=OK and class=0, and the service line must show nvlddmkm=0.
The HwSchMode line shows the scheduling value and whether the tools set it (any present or legacy-recorded
RmDisableVgpuHwsBypass value is also shown).
"driver-files.ps1 -Status" shows original or replaced per driver file.

Linux
-----
Run as root from this disc:
    sh linux/install.sh
It asks before each change: [y]es / [n]o / [a]ll (a = yes to this and every remaining step), and before each
question says what the step changes, what problem it solves and what stops working if you skip it. At the end
it prints a summary and says whether a VM restart is needed.

The steps:
 1. NVIDIA's guest driver.
    - No NVIDIA driver installed: the driver in nvidia/linux is installed ("Install NVIDIA's guest driver <version>
      from this disc now? [Y/n]"). Without a driver on this disc, install NVIDIA's guest driver yourself, then run
      install.sh again.
    - An NVIDIA driver installed and a driver on this disc: one question, [r]eplace, [p]atch or [s]kip, as on
      Windows. Replace is also the default when NVIDIA's kernel module is not built for the running kernel, and
      when it is NVIDIA's open kernel module (module license Dual MIT/GPL), which cannot work with this host.
      --existing=patch or --existing=replace chooses without a question. Replace of a driver that a package
      installed (.deb or .rpm) removes that package with the package manager; otherwise nvidia-uninstall removes it.
    - NVIDIA's open kernel module installed and no driver on this disc, or patch or skip chosen: install.sh changes
      nothing, exits with code 1 and says how to install NVIDIA's proprietary kernel module.
    - Before NVIDIA's installer runs, missing prerequisites are installed after one question that lists the
      packages and the commands: a C compiler and make, the headers of the running kernel, dkms, the 32-bit C
      library (for 32-bit programs) and python3, with apt (Debian, Ubuntu), dnf (Fedora, RHEL), zypper (openSUSE)
      or pacman (Arch Linux). When the package manager has only a newer kernel's headers, the tools say to update
      the system, restart the VM and run them again. Without one of these package managers they name what is
      missing and stop.
    - A running desktop is stopped after one question ("Stop the desktop now? [Y/n]") and started again when
      NVIDIA's installer is done. When install.sh runs in a terminal of that desktop, it stops instead and asks you
      to run it from a text console (Ctrl+Alt+F3) or over ssh.
    - NVIDIA's installer runs with --silent --kernel-module-type=proprietary (NVIDIA's proprietary kernel module).
      It registers its kernel module with DKMS when dkms is installed, so later kernel updates rebuild it, and puts
      NVIDIA's 32-bit libraries next to the 32-bit C library. If it fails, install.sh stops with its exit code (see
      /var/log/nvidia-installer.log). When the nouveau driver is in use, NVIDIA's installer turns it off for the next
      start: install.sh rebuilds the initramfs and asks you to restart the VM and run it again.
    - Guest kernel: NVIDIA's guest drivers 580.159.03 (vGPU software 19.5) and 620.73.04 (vGPU software 21.1) build on
      guest kernels up to 7.0. When a newer kernel removes a header the driver includes (such as linux/of_gpio.h in
      Linux 7.1), install.sh says so; on a rolling distribution (Fedora, Arch Linux), start the VM with a kernel of
      7.0 or older, for example the LTS kernel.
    - NVIDIA's .run guest driver installs /usr/src/nvidia-<version>/pahole.sh without its execute bit. On kernels
      whose headers build module BTF (6.12 and newer, for example Debian bookworm-backports and Debian 13), a kernel
      update then fails NVIDIA's DKMS rebuild with "pahole.sh: Permission denied" and leaves the kernel package half
      configured. install.sh sets the bit. To repair a guest that is already stuck, run as root:
          chmod +x /usr/src/nvidia-<version>/pahole.sh && dpkg --configure -a
 2. Every driver file is checked before anything changes. A file that does not match the expected binary pattern
    (as in a newer driver build) is skipped with a warning and stays as NVIDIA shipped it; the other files are
    still patched. When a file holds that code but not the bytes this release expects, install.sh names each such
    file with the reason, changes nothing (also not the setting) and exits with code 1.
 3. The driver setting: one line for the nvidia module in /etc/modprobe.d/nvidia-vgpu-guest.conf, then the initramfs
    is rebuilt (update-initramfs -u -k all, dracut -f or mkinitcpio -P). The setting follows the detected NVIDIA PCI
    devices in the guest:
     - Ampere-only guest: NVIDIA's stock guest driver needs no guest patches, so steps 3 and 4 are skipped while
       driver installation (--kernel-module-type=proprietary) and pahole.sh still run. Pass --force-patch to apply
       the setting and driver file patches anyway.
     - Ada-only guest (no Blackwell detected): writes RMSetVgpuGspPluginOffloadMode=0 only:
           options nvidia NVreg_RegistryDwords="RMSetVgpuGspPluginOffloadMode=0"
     - Blackwell guest, pre-attach template with no NVIDIA PCI device detected, or --force-patch: writes both:
           options nvidia NVreg_RegistryDwords="RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6"
    install.sh warns when another file in /etc/modprobe.d/ also sets NVreg_RegistryDwords and can override it.
 4. The driver files listed for your driver version in driver-rows.tsv (nvidia-gridd, libcuda, the OpenCL library
    libnvidia-opencl, the X driver nvidia_drv.so), one question for the set (skipped on Ampere-only guests unless
    --force-patch is given): a few bytes of each file are patched
    so that the guest's NVIDIA components work with this host's configuration record. The originals are saved under
    /var/lib/geforce-sriov/driver-file/, and nvidia-gridd is restarted; restart CUDA and OpenCL programs and the X
    desktop (or the VM) so they load the patched files.
    libcuda and libnvidia-opencl are the files that ldconfig lists for libcuda.so.1 and libnvidia-opencl.so.1,
    followed to the real files: the 64-bit library and, when the 32-bit libraries are installed, the 32-bit one.
    nvidia_drv.so is looked up in the X module folders. libnvidia-opencl and nvidia_drv.so are skipped when they
    are not installed (a guest without OpenCL or without X). When libraries that the X driver loads are not
    installed (for example libcrypto.so.3 of OpenSSL 3), the X driver is patched all the same and the summary
    names them; install them with your package manager. A driver version that has no row is not recognized: a
    warning says the guest tools have nothing to apply, no file changes and the exit code is 0; a driver version whose files need no change (a row with the
    pattern - in driver-rows.tsv) is supported and the summary says "needs no change". If one file cannot be
    replaced, every file this run replaced is put back and install.sh exits with code 1. The driver version is read
    from the installed libcuda, so the tools work also when the nvidia module does not load.

A second run changes nothing. No questions (the same explanations are printed, as a log):
    sh linux/install.sh --yes
With --yes the driver on this disc is installed; an installer found elsewhere is not run. Add --force-patch to apply
the modprobe setting and driver file patches on an Ampere-only guest anyway (and to include Rm4598628 on Ada-only).
The exit code is 0 done, 1 failed, 2 wrong usage, or the exit code of NVIDIA's installer when it fails.

sh linux/uninstall.sh (or --yes for no questions) asks "Remove NVIDIA's guest driver too? [Y/n]" as on Windows,
puts the saved files back, removes the modprobe file (and rebuilds the initramfs), then removes NVIDIA's driver
(nvidia-uninstall, or the package manager for a driver from a package). --yes removes the driver unless
--keep-driver is given. Restart the VM afterwards.

To check, read /proc/driver/nvidia/params: its RegistryDwords line must show the value above.
"sh linux/driver-files.sh status" shows original or replaced per file.

NVIDIA license
--------------
Users set up and manage their own NVIDIA license; the guest tools only change NVIDIA's guest driver files so that
your NVIDIA license works in a VM on this host. For the client configuration token and gridd.conf, see
NVIDIA's licensing guide:
    https://docs.nvidia.com/vgpu/latest/grid-licensing-user-guide/configuring-nls-licensed-client.html

License
-------
The files on this disc belong to geforce-sriov and are MIT licensed like the rest of that project. The files in the
nvidia folder are NVIDIA's, from your own download, under NVIDIA's license.
