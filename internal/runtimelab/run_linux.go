//go:build linux

// Package runtimelab contains the explicitly non-production Linux container
// demonstration shared by the standard and legacy command entry points.
package runtimelab

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	bridgeName    = "br0"
	hostIP        = "10.200.1.1/24"
	defaultRootFS = "./rootfs"
	baseCgroup    = "/sys/fs/cgroup/mydocker"
)

var (
	memLimit    string
	cpuLimit    int
	useID       string
	containerIP string
	cmdArgs     []string
)

// Main runs the Runtime Lab command.
func Main() {
	if len(os.Args) > 1 && os.Args[1] == "child-mode" {
		if len(os.Args) < 6 {
			fmt.Fprintln(os.Stderr, "runtime-lab: child-mode requires IP, rootfs, ID, and command")
			os.Exit(2)
		}
		runChild()
		return
	}

	flag.StringVar(&memLimit, "m", "", "Memory limit (e.g. 100M)")
	flag.IntVar(&cpuLimit, "c", 0, "CPU limit percent (e.g. 20)")
	flag.StringVar(&useID, "id", "", "Resume existing container ID")
	flag.Parse()

	args := flag.Args()
	if len(args) < 1 {
		fmt.Println("Usage: mydocker [-m 100M] [-c 20] <IP> [COMMAND...]")
		os.Exit(1)
	}
	containerIP = args[0]
	if len(args) > 1 {
		cmdArgs = args[1:]
	} else {
		cmdArgs = []string{"/bin/sh"}
	}
	if err := validateOptions(); err != nil {
		fmt.Fprintln(os.Stderr, "runtime-lab:", err)
		os.Exit(2)
	}

	if os.Geteuid() != 0 {
		fmt.Println("Error: Must run as root")
		os.Exit(1)
	}

	status, err := runParent()
	if err != nil {
		fmt.Fprintln(os.Stderr, "runtime-lab:", err)
		if status == 0 {
			status = 1
		}
	}
	os.Exit(status)
}

func validateOptions() error {
	if useID != "" && !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(useID) {
		return errors.New("-id must contain exactly 8 lowercase hexadecimal characters")
	}
	ipText := containerIP
	if !strings.Contains(ipText, "/") {
		ipText += "/24"
	}
	prefix, err := netip.ParsePrefix(ipText)
	bridgeSubnet := netip.MustParsePrefix("10.200.1.0/24")
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() != 24 || !bridgeSubnet.Contains(prefix.Addr()) {
		return errors.New("IP must be an IPv4 address in 10.200.1.2 through 10.200.1.254, with optional /24")
	}
	last := prefix.Addr().As4()[3]
	if last < 2 || last == 255 {
		return errors.New("IP must not select the bridge, network, or broadcast address")
	}
	if cpuLimit < 0 || cpuLimit > math.MaxInt/1000 {
		return errors.New("-c must be a nonnegative CPU percentage without quota overflow")
	}
	if memLimit != "" && memLimit != "max" {
		parts := regexp.MustCompile(`^([1-9][0-9]*)([KMGTPE]?)$`).FindStringSubmatch(memLimit)
		if parts == nil {
			return errors.New("-m must be a positive byte count, optionally suffixed K, M, G, T, P, E, or max")
		}
		value, err := strconv.ParseUint(parts[1], 10, 64)
		shift := uint(0)
		if parts[2] != "" {
			shift = uint(strings.Index("KMGTPE", parts[2])+1) * 10
		}
		if err != nil || value > math.MaxInt64>>shift {
			return errors.New("-m exceeds the supported memory byte count")
		}
		memLimit = strconv.FormatUint(value<<shift, 10)
	}
	return nil
}

func allocateContainerDirectory(baseDir string) (string, string, error) {
	containers := filepath.Join(baseDir, "containers")
	if useID != "" {
		directory := filepath.Join(containers, useID)
		info, err := os.Lstat(directory)
		if err != nil {
			return "", "", fmt.Errorf("resume container %s: %w", useID, err)
		}
		if !info.IsDir() {
			return "", "", errors.New("resume container must be an existing directory, not a symlink")
		}
		return useID, directory, nil
	}
	if err := os.MkdirAll(containers, 0o755); err != nil {
		return "", "", err
	}
	for range 16 {
		var random [4]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", "", err
		}
		id := hex.EncodeToString(random[:])
		directory := filepath.Join(containers, id)
		if err := os.Mkdir(directory, 0o755); err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", "", err
		}
		return id, directory, nil
	}
	return "", "", errors.New("could not allocate a unique Runtime Lab container directory")
}

// Record each acquisition immediately. The shared bridge and cgroup parent
// outlive a run; only a newly allocated, unstarted container can be rolled back.
type runResources struct {
	rollbackDir string
	mergedDir   string
	cgroupDir   string
	vethHost    string
}

func runParent() (status int, err error) {
	baseDir, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	id, dir, err := allocateContainerDirectory(baseDir)
	if err != nil {
		return 1, err
	}
	// Acquire the lock before advertising a new ID and hold it through cleanup.
	lock, err := os.Open(dir)
	if err == nil {
		defer lock.Close()
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		if useID == "" && !errors.Is(err, syscall.EWOULDBLOCK) {
			err = errors.Join(err, os.Remove(dir))
		}
		return 1, fmt.Errorf("lock container %s: %w", id, err)
	}
	var resources runResources
	if useID == "" {
		resources.rollbackDir = dir
		fmt.Printf("=== Allocating New Container ID: %s ===\n", id)
	} else {
		fmt.Printf("=== Resuming Container ID: %s ===\n", id)
	}
	defer func() {
		if cleanupErr := resources.cleanup(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup container %s: %w", id, cleanupErr))
		}
	}()
	if err := resources.mountOverlay(dir, filepath.Join(baseDir, defaultRootFS)); err != nil {
		return 1, err
	}

	args := []string{"child-mode", containerIP, resources.mergedDir, id}
	cmd := exec.Command("/proc/self/exe", append(args, cmdArgs...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC,
	}

	if err := cmd.Start(); err != nil {
		return 1, err
	}
	defer func() {
		// Reap a child still waiting for its interface before removing resources.
		if cmd.ProcessState == nil {
			if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				err = errors.Join(err, killErr)
			}
			var exitError *exec.ExitError
			if waitErr := cmd.Wait(); waitErr != nil && !errors.As(waitErr, &exitError) {
				err = errors.Join(err, waitErr)
			}
		}
	}()
	pid := cmd.Process.Pid
	fmt.Printf("Container started with Host PID: %d\n", pid)
	if err := resources.setupCgroups(id, pid); err != nil {
		return 1, fmt.Errorf("configure cgroup: %w", err)
	}
	if err := resources.setupNetwork(id, pid); err != nil {
		return 1, fmt.Errorf("configure network: %w", err)
	}
	// Preserve the upper layer even when the user command exits nonzero.
	resources.rollbackDir = ""
	return childStatus(cmd.Wait())
}

func childStatus(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		return 1, fmt.Errorf("wait for child: %w", err)
	}
	if status, ok := exitError.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return exitError.ExitCode(), nil
}

func (r *runResources) mountOverlay(dir, baseImage string) error {
	upper := filepath.Join(dir, "upper")
	work := filepath.Join(dir, "work")
	merged := filepath.Join(dir, "merged")
	for _, path := range []string{upper, work, merged} {
		if err := os.Mkdir(path, 0o755); err != nil {
			info, statErr := os.Lstat(path)
			if !os.IsExist(err) || statErr != nil || !info.IsDir() {
				return err
			}
		}
	}
	// util-linux returns 32 specifically for an existing non-mountpoint.
	err := exec.Command("mountpoint", "-q", merged).Run()
	if err == nil {
		return fmt.Errorf("refusing already mounted container path %s", merged)
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 32 {
		return fmt.Errorf("check mountpoint %s: %w", merged, err)
	}
	fmt.Println("Mounting OverlayFS...")
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", baseImage, upper, work)
	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return fmt.Errorf("mount OverlayFS: %w", err)
	}
	r.mergedDir = merged
	return nil
}

func runChild() {
	ip := os.Args[2]
	rootfs := os.Args[3]
	id := os.Args[4]
	userCmd := os.Args[5:]

	fmt.Printf("--- Container Ready (%s) ---\n", id)

	must(syscall.Sethostname([]byte("container-" + id)))
	must(syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""))
	must(syscall.Chdir(rootfs))

	mountTmpfs("dev", "tmpfs")
	mountProc("proc")
	mountSys("sys")

	waitForInterface()

	if !strings.Contains(ip, "/") {
		ip += "/24"
	}
	must(exec.Command("ip", "addr", "add", ip, "dev", "eth0").Run())
	must(exec.Command("ip", "link", "set", "eth0", "up").Run())
	must(exec.Command("ip", "link", "set", "lo", "up").Run())

	gateway := strings.Split(hostIP, "/")[0]
	must(exec.Command("ip", "route", "add", "default", "via", gateway).Run())

	must(syscall.Chroot("."))
	must(syscall.Chdir("/"))

	env := []string{"PS1=[go-docker] # ", "PATH=/bin:/usr/bin:/sbin:/usr/sbin"}
	cmdPath, err := exec.LookPath(userCmd[0])
	if err != nil {
		cmdPath = userCmd[0]
	}

	must(syscall.Exec(cmdPath, userCmd, env))
}

func (r *runResources) setupCgroups(id string, pid int) error {
	cgDir := filepath.Join(baseCgroup, id)
	if err := os.MkdirAll(baseCgroup, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(baseCgroup, "cgroup.subtree_control"), []byte("+cpu +memory"), 0o644); err != nil {
		return err
	}
	if err := os.Mkdir(cgDir, 0o755); err != nil {
		return err
	}
	r.cgroupDir = cgDir

	if memLimit != "" {
		fmt.Printf("Limit Memory: %s\n", memLimit)
		if err := os.WriteFile(filepath.Join(cgDir, "memory.max"), []byte(memLimit), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(cgDir, "memory.swap.max"), []byte("0"), 0o644); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if cpuLimit > 0 {
		fmt.Printf("Limit CPU: %d%%\n", cpuLimit)
		limit := fmt.Sprintf("%d 100000", cpuLimit*1000)
		if err := os.WriteFile(filepath.Join(cgDir, "cpu.max"), []byte(limit), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(cgDir, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644)
}

func runIP(args ...string) error {
	output, err := exec.Command("ip", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (r *runResources) setupNetwork(id string, pid int) error {
	host, peer := "vethh-"+id, "vethc-"+id
	if err := runIP("link", "show", "dev", bridgeName); err != nil {
		if err := runIP("link", "add", bridgeName, "type", "bridge"); err != nil {
			return err
		}
	}
	if err := runIP("link", "set", bridgeName, "up"); err != nil {
		return err
	}
	if err := runIP("addr", "replace", hostIP, "dev", bridgeName); err != nil {
		return err
	}
	// A name collision is not permission to delete an existing interface.
	if err := runIP("link", "add", host, "type", "veth", "peer", "name", peer); err != nil {
		return err
	}
	r.vethHost = host
	if err := runIP("link", "set", host, "master", bridgeName); err != nil {
		return err
	}
	if err := runIP("link", "set", host, "up"); err != nil {
		return err
	}
	return runIP("link", "set", peer, "netns", strconv.Itoa(pid))
}

func deleteVeth(name string) error {
	err := runIP("link", "del", name)
	if err == nil {
		return nil
	}
	// Namespace teardown normally removes both ends. Confirm absence in
	// the current network namespace instead of swallowing arbitrary errors.
	links, listErr := net.Interfaces()
	if listErr != nil {
		return errors.Join(err, listErr)
	}
	for _, link := range links {
		if link.Name == name {
			return err
		}
	}
	return nil
}

func (r *runResources) cleanup() error {
	var result error
	if r.vethHost != "" {
		result = errors.Join(result, deleteVeth(r.vethHost))
	}
	if r.cgroupDir != "" {
		if err := os.Remove(r.cgroupDir); err != nil && !os.IsNotExist(err) {
			result = errors.Join(result, err)
		}
	}
	if r.mergedDir != "" {
		if err := syscall.Unmount(r.mergedDir, 0); err != nil {
			// Never walk a container directory while its overlay is mounted.
			return errors.Join(result, fmt.Errorf("unmount %s: %w", r.mergedDir, err))
		}
	}
	if r.rollbackDir != "" {
		// Never recurse into merged, even if a foreign mount appeared there.
		if err := os.Remove(filepath.Join(r.rollbackDir, "merged")); err != nil && !os.IsNotExist(err) {
			return errors.Join(result, err)
		}
		result = errors.Join(result, os.RemoveAll(r.rollbackDir))
	}
	return result
}

func waitForInterface() {
	for range 50 {
		ifaces, _ := os.ReadDir("sys/class/net")

		for _, iface := range ifaces {
			if strings.HasPrefix(iface.Name(), "vethc-") {
				_ = exec.Command("ip", "link", "set", iface.Name(), "name", "eth0").Run()
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	panic("Timeout waiting for network interface")
}

func mountProc(target string) {
	must(os.MkdirAll(target, 0o755))
	must(syscall.Mount("proc", target, "proc", 0, ""))
}

func mountSys(target string) {
	must(os.MkdirAll(target, 0o755))
	must(syscall.Mount("sysfs", target, "sysfs", 0, ""))
}

func mountTmpfs(target, name string) {
	must(os.MkdirAll(target, 0o755))
	must(syscall.Mount(name, target, "tmpfs", 0, ""))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
