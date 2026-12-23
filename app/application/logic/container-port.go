package logic

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	agentTypes "github.com/donknap/dpanel/app/agent/types"
	statLogic "github.com/donknap/dpanel/app/common/logic/stat"
	"github.com/donknap/dpanel/common/function"
	serviceAgent "github.com/donknap/dpanel/common/service/agent"
	"github.com/donknap/dpanel/common/service/agent/factor"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/patrickmn/go-cache"
)

type ContainerPort struct{}

const (
	containerPortCheckMaxContainers = 256
	containerPortCheckMaxPorts      = 4096
)

type ContainerPortCache struct {
	agentTypes.PortCheckResult
	HostPortList []container.Port
	Status       string
}

func (ContainerPort) CheckablePorts(info container.InspectResponse) ([]string, bool) {
	if info.State == nil || !info.State.Running || info.HostConfig == nil ||
		info.HostConfig.NetworkMode == network.NetworkNone {
		return nil, false
	}
	if info.Config != nil {
		if hidden, exists := info.Config.Labels[define.DPanelLabelContainerHidden]; exists &&
			(hidden == "true" || hidden == "1") {
			return nil, false
		}
	}
	if info.HostConfig.NetworkMode == network.NetworkHost {
		return make([]string, 0), true
	}
	if info.NetworkSettings == nil {
		return nil, false
	}
	ports := make([]string, 0)
	seenPorts := make(map[string]struct{})
	for port, bindings := range info.NetworkSettings.Ports {
		protocol := strings.ToLower(port.Proto())
		if protocol != "tcp" && protocol != "udp" {
			continue
		}
		for _, binding := range bindings {
			value, err := strconv.ParseUint(binding.HostPort, 10, 16)
			if err != nil || value == 0 {
				continue
			}
			family := "4"
			if strings.Contains(binding.HostIP, ":") {
				family = "6"
			}
			address := fmt.Sprintf("%d/%s%s", value, protocol, family)
			if _, exists := seenPorts[address]; exists {
				continue
			}
			seenPorts[address] = struct{}{}
			ports = append(ports, address)
		}
	}
	if len(ports) == 0 {
		return nil, false
	}
	sort.Strings(ports)
	return ports, true
}

func (ContainerPort) Check(
	ctx context.Context, dockerSdk *docker.Client, targets []serviceAgent.PortCheckTarget,
) ([]agentTypes.PortCheckResult, error) {
	if dockerSdk.DockerEnv == nil || !dockerSdk.DockerEnv.EnableSystemStat {
		return nil, function.ErrorMessage(define.ErrorMessageContainerPortRequiresSystemStat)
	}
	if len(targets) > containerPortCheckMaxContainers {
		return nil, fmt.Errorf("container port check supports at most %d containers", containerPortCheckMaxContainers)
	}
	portTotal := 0
	for _, target := range targets {
		portTotal += len(target.Ports)
		if portTotal > containerPortCheckMaxPorts {
			return nil, fmt.Errorf("container port check supports at most %d ports", containerPortCheckMaxPorts)
		}
	}
	if err := (statLogic.Stat{}).ReconcileSystemStat(dockerSdk); err != nil {
		return nil, err
	}
	client, err := serviceAgent.NewClient(dockerSdk, factor.MonitorName)
	if err != nil {
		return nil, err
	}
	result, err := client.CheckPorts(ctx, targets)
	if err != nil {
		return nil, err
	}
	for index, item := range result {
		entry := ContainerPortCache{PortCheckResult: item}
		// 只有 Host 模式由 Agent 发现端口，普通映射以 Docker 列表为准。
		if len(targets[index].Ports) == 0 {
			for _, port := range item.Ports {
				if port.Port == "0" {
					entry.Status = port.Status
					break
				}
				// CheckPorts 已校验地址为 <端口>/<tcp|udp><4|6>。
				number, protocol, _ := strings.Cut(port.Port, "/")
				value, err := strconv.ParseUint(number, 10, 16)
				if err != nil {
					return nil, err
				}
				ip := "0.0.0.0"
				if protocol[3] == '6' {
					ip = "::"
				}
				entry.HostPortList = append(entry.HostPortList, container.Port{
					IP: ip, PublicPort: uint16(value), PrivatePort: uint16(value), Type: protocol[:3],
				})
			}
		}
		storage.Cache.Set(
			fmt.Sprintf(storage.CacheKeyDockerContainerPort, dockerSdk.Name, item.ContainerID),
			entry,
			cache.DefaultExpiration,
		)
	}
	return result, nil
}

func (ContainerPort) LoadCache(
	dockerName string, targets []serviceAgent.PortCheckTarget,
) []agentTypes.PortCheckResult {
	result := make([]agentTypes.PortCheckResult, 0, len(targets))
	for _, target := range targets {
		item, exists := storage.LoadCache[ContainerPortCache](
			fmt.Sprintf(storage.CacheKeyDockerContainerPort, dockerName, target.ContainerID),
		)
		if !exists {
			item.ContainerID = target.ContainerID
			item.Ports = make([]agentTypes.PortCheckItem, 0)
		}
		result = append(result, item.PortCheckResult)
	}
	return result
}
