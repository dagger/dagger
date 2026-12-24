// Copyright 2019 dnsname authors
// Copyright 2017 CNI authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// This is a post-setup plugin that establishes port forwarding - using iptables,
// from the host's network interface(s) to a pod's network interface.
//
// It is intended to be used as a chained CNI plugin, and determines the container
// IP from the previous result. If the result includes an IPv6 address, it will
// also be configured. (IPTables will not forward cross-family).
//
// This has one notable limitation: it does not perform any kind of reservation
// of the actual host port. If there is a service on the host, it will have all
// its traffic captured by the container. If another container also claims a given
// port, it will capture the traffic - it is last-write-wins.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/dagger/dagger/network/dnshosts"
	"github.com/gofrs/flock"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
)

func cmdAdd(args *skel.CmdArgs) error {
	netConf, result, podname, err := parseConfig(args.StdinData, args.Args)
	if err != nil {
		return errors.Wrap(err, "failed to parse config")
	}

	if netConf.PrevResult == nil {
		return errors.Errorf("must be called as chained plugin")
	}

	ips, err := getIPs(result)
	if err != nil {
		return err
	}

	nameservers, err := getInterfaceAddresses(result.Interfaces[0].Name)
	if err != nil {
		return err
	}
	aliases := netConf.RuntimeConfig.Aliases[netConf.Name]
	// A container with no name and no aliases has nothing to resolve: its
	// hosts entry would be a bare IP that only makes dnsmasq reload, and that
	// DEL can never match, so it would stay for the engine's life.
	if podname != "" || len(aliases) > 0 {
		reloaded, err := addHostsEntry(netConf, podname, aliases, ips)
		if err != nil {
			return err
		}
		// dnsmasq listens on the bridge's addresses in its own network
		// namespace. Under RootlessKit, CNI runs in a detached namespace, where
		// those addresses have no listener, so the wait would only time out.
		if reloaded && !inOtherNetNS(netConf.Pidfile) {
			// The caller looks the name up as soon as ADD returns.
			name := podname
			if name == "" {
				name = aliases[0]
			}
			servers := make([]string, 0, len(nameservers))
			for _, ns := range nameservers {
				servers = append(servers, net.JoinHostPort(ns, "53"))
			}
			// A name that doesn't resolve yet leaves the container usable by
			// its address, so ADD still succeeds.
			if err := waitResolves(context.Background(), servers, name, ipsOf(ips), resolveTimeout); err != nil {
				logrus.Warnf("dnsmasq has not loaded the hosts entry of %s: %v", name, err)
			}
		}
	}
	// keep anything that was passed in already
	nameservers = append(nameservers, result.DNS.Nameservers...)
	result.DNS.Nameservers = nameservers
	// add dns search domain
	result.DNS.Search = append(result.DNS.Search, netConf.DomainName)
	// Pass through the previous result
	return types.PrintResult(result, netConf.CNIVersion)
}

// addHostsEntry appends the container's entry to the dnsmasq hosts file and
// signals dnsmasq to reload it. It reports whether dnsmasq was running to be
// signaled.
func addHostsEntry(netConf *DNSNameConf, podname string, aliases []string, ips []*net.IPNet) (bool, error) {
	lock := flock.New(netConf.Lockfile)
	if err := lock.Lock(); err != nil {
		return false, err
	}
	defer func() {
		if err := lock.Unlock(); err != nil {
			logrus.Errorf("unable to release lock for %q: %v", netConf.Hosts, err)
		}
	}()

	if err := appendToFile(netConf.Hosts, podname, aliases, ips); err != nil {
		return false, err
	}
	// Now we need to HUP
	return dnshosts.Reload(netConf.Pidfile)
}

// Do not return an error, otherwise cni will stop
// and not invoke the following plugins del command.
func cmdDel(args *skel.CmdArgs) error {
	netConf, result, podname, err := parseConfig(args.StdinData, args.Args)
	if err != nil {
		logrus.Error(errors.Wrap(err, "failed to parse config"))
		return nil
	} else if result == nil {
		return nil
	}

	lock := flock.New(netConf.Lockfile)
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() {
		if err := lock.Unlock(); err != nil {
			logrus.Errorf("unable to release lock for %q: %v", netConf.Hosts, err)
		}
	}()

	ips, err := getIPs(result)
	if err != nil {
		logrus.Error(err)
		return nil
	}
	// Remove only this container's entries: another container may already
	// have the same hostname, such as a restarted service whose previous
	// instance is still being torn down.
	found, err := dnshosts.Remove(netConf.Hosts, podname, ipsOf(ips))
	if err != nil {
		logrus.Error(err)
		return nil
	}
	if !found {
		logrus.Debugf("a record for %s was never found in %s", podname, netConf.Hosts)
		return nil
	}

	// Now we need to HUP
	if _, err := dnshosts.Reload(netConf.Pidfile); err != nil {
		logrus.Error(err)
	}
	return nil
}

func ipsOf(nets []*net.IPNet) []net.IP {
	ips := make([]net.IP, 0, len(nets))
	for _, n := range nets {
		ips = append(ips, n.IP)
	}
	return ips
}

func main() {
	cniFuncs := skel.CNIFuncs{
		Add:   cmdAdd,
		Check: cmdCheck,
		Del:   cmdDel,
	}
	skel.PluginMainFuncs(cniFuncs, version.All, getVersion())
}

func cmdCheck(args *skel.CmdArgs) error {
	netConf, result, _, err := parseConfig(args.StdinData, args.Args)
	if err != nil {
		return errors.Wrap(err, "failed to parse config")
	}

	// Ensure we have previous result.
	if result == nil {
		return errors.Errorf("Required prevResult missing")
	}

	lock := flock.New(netConf.Lockfile)
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() {
		if err := lock.Unlock(); err != nil {
			logrus.Errorf("unable to release lock for %q: %v", netConf.Hosts, err)
		}
	}()

	if _, err := getProcess(netConf.Pidfile); err != nil {
		return fmt.Errorf("dnsmasq instance not running: %w", err)
	}

	return nil
}

type podname struct {
	types.CommonArgs
	K8S_POD_NAME types.UnmarshallableString `json:"podname,omitempty"` //nolint:staticcheck
}

// parseConfig parses the supplied configuration (and prevResult) from stdin.
func parseConfig(stdin []byte, args string) (*DNSNameConf, *current.Result, string, error) {
	conf := DNSNameConf{}
	if err := json.Unmarshal(stdin, &conf); err != nil {
		return nil, nil, "", errors.Wrap(err, "failed to parse network configuration")
	}

	// Parse previous result.
	var result *current.Result
	if conf.RawPrevResult != nil {
		var err error
		if err = version.ParsePrevResult(&conf.NetConf); err != nil {
			return nil, nil, "", errors.Wrap(err, "could not parse prevResult")
		}
		result, err = current.NewResultFromResult(conf.PrevResult)
		if err != nil {
			return nil, nil, "", errors.Wrap(err, "could not convert result to current version")
		}
	}
	e := podname{}
	if err := types.LoadArgs(args, &e); err != nil {
		return nil, nil, "", err
	}
	return &conf, result, string(e.K8S_POD_NAME), nil
}

// inOtherNetNS reports whether the process whose PID is in pidfile is known
// to be in another network namespace than this process. Reading another
// process's namespace needs ptrace access to it, which a container without
// CAP_SYS_PTRACE lacks for dnsmasq once it has changed its credentials; then
// it is not known.
func inOtherNetNS(pidfile string) bool {
	pid, err := os.ReadFile(pidfile)
	if err != nil {
		return false
	}
	theirs, err := os.Stat(fmt.Sprintf("/proc/%s/ns/net", strings.TrimSpace(string(pid))))
	if err != nil {
		return false
	}
	ours, err := os.Stat("/proc/self/ns/net")
	if err != nil {
		return false
	}
	return !os.SameFile(ours, theirs)
}
