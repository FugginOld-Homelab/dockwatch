package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	sdkClient "github.com/docker/docker/client"
	log "github.com/sirupsen/logrus"

	"github.com/fugginold/dockwatch/pkg/registry"
	"github.com/fugginold/dockwatch/pkg/registry/digest"
	t "github.com/fugginold/dockwatch/pkg/types"
)

const defaultStopSignal = "SIGTERM"

// maxExecOutputBytes caps how much of a lifecycle hook's output is read into memory.
// A hook that writes without bound should not be able to exhaust the daemon it is
// supposed to be maintaining.
const maxExecOutputBytes = 1 << 20

// ErrRemovalUnconfirmed means the removal was accepted by the daemon but had not
// finished within the budget. The container is very likely gone a moment later, so
// treating this as a failed stop is what loses it for good: the caller skips the
// recreate and the daemon completes the removal regardless.
//
// The recreate is safe to attempt on this: docker enforces name uniqueness, and
// dockwatch recreates under the old name, so if the container really is still
// there the create fails with a name conflict and nothing is destroyed. (It will
// be stopped rather than running at that point -- the kill was already sent --
// which is exactly where the old behaviour left it too.) A pending removal targets
// the old container ID, so it cannot reach through and delete the new one.
var ErrRemovalUnconfirmed = errors.New("container removal not confirmed within the timeout")

// containerRemovalTimeout is the minimum time we allow the daemon to finish removing
// a container. It is deliberately decoupled from the user's --stop-timeout: that
// budget covers the graceful stop, and removal is a separate operation whose duration
// depends on the writable layer rather than on the process shutting down.
//
// The costs are asymmetric. Waiting too long only slows an update cycle, while
// giving up too early reports a failed stop for a container the daemon removes
// moments later -- and the restart pass then skips it, so it is gone for good.
// A var rather than a const so a test can shrink it: the 60s floor otherwise makes
// the timeout path untestable, and that path is load-bearing -- it is what tells
// the caller to recreate instead of dropping the container.
var containerRemovalTimeout = 1 * time.Minute

// removalTimeout is the budget for confirming a removal. containerRemovalTimeout is a
// floor rather than a fixed value, so a caller that deliberately asks for longer --
// cleanupExcessDockwatchs passes 10 minutes -- still gets what it asked for.
func removalTimeout(stopTimeout time.Duration) time.Duration {
	return max(stopTimeout, containerRemovalTimeout)
}

// A Client is the interface through which dockwatch interacts with the
// Docker API.
type Client interface {
	Ping() error
	ListContainers(t.Filter) ([]t.Container, error)
	GetContainer(containerID t.ContainerID) (t.Container, error)
	StopContainer(t.Container, time.Duration) error
	StartContainer(t.Container) (t.ContainerID, error)
	RenameContainer(t.Container, string) error
	IsContainerStale(t.Container, t.UpdateParams) (stale bool, latestImage t.ImageID, err error)
	ExecuteCommand(containerID t.ContainerID, command string, timeout int) (SkipUpdate bool, err error)
	RemoveImageByID(t.ImageID) error
	WarnOnHeadPullFailed(container t.Container) bool
}

// NewClient returns a new Client instance which can be used to interact with
// the Docker API.
// The client reads its configuration from the following environment variables:
//   - DOCKER_HOST			the docker-engine host to send api requests to
//   - DOCKER_TLS_VERIFY		whether to verify tls certificates
//   - DOCKER_API_VERSION	pin a specific docker api version (optional)
//
// When DOCKER_API_VERSION is unset the client negotiates the highest API
// version the daemon supports, instead of pinning an old default.
func NewClient(opts ClientOptions) (Client, error) {
	cli, err := sdkClient.NewClientWithOpts(sdkClient.FromEnv, sdkClient.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}

	return dockerClient{
		api:           cli,
		ClientOptions: opts,
	}, nil
}

// ClientOptions contains the options for how the docker client wrapper should behave
type ClientOptions struct {
	RemoveVolumes     bool
	IncludeStopped    bool
	ReviveStopped     bool
	IncludeRestarting bool
	WarnOnHeadFailed  WarningStrategy
}

// WarningStrategy is a value determining when to show warnings
type WarningStrategy string

const (
	// WarnAlways warns whenever the problem occurs
	WarnAlways WarningStrategy = "always"
	// WarnNever never warns when the problem occurs
	WarnNever WarningStrategy = "never"
	// WarnAuto skips warning when the problem was expected
	WarnAuto WarningStrategy = "auto"
)

type dockerClient struct {
	api sdkClient.APIClient
	ClientOptions
}

func (client dockerClient) WarnOnHeadPullFailed(container t.Container) bool {
	if client.WarnOnHeadFailed == WarnAlways {
		return true
	}
	if client.WarnOnHeadFailed == WarnNever {
		return false
	}

	return registry.WarnOnAPIConsumption(container)
}

func (client dockerClient) Ping() error {
	_, err := client.api.Ping(context.Background())
	return err
}

func (client dockerClient) ListContainers(fn t.Filter) ([]t.Container, error) {
	cs := []t.Container{}
	bg := context.Background()

	if client.IncludeStopped && client.IncludeRestarting {
		log.Debug("Retrieving running, stopped, restarting and exited containers")
	} else if client.IncludeStopped {
		log.Debug("Retrieving running, stopped and exited containers")
	} else if client.IncludeRestarting {
		log.Debug("Retrieving running and restarting containers")
	} else {
		log.Debug("Retrieving running containers")
	}

	filter := client.createListFilter()
	containers, err := client.api.ContainerList(
		bg,
		container.ListOptions{
			Filters: filter,
		})

	if err != nil {
		return nil, err
	}

	for _, runningContainer := range containers {

		c, err := client.GetContainer(t.ContainerID(runningContainer.ID))
		if err != nil {
			return nil, err
		}

		if fn(c) {
			cs = append(cs, c)
		}
	}

	return cs, nil
}

func (client dockerClient) createListFilter() filters.Args {
	filterArgs := filters.NewArgs()
	filterArgs.Add("status", "running")

	if client.IncludeStopped {
		filterArgs.Add("status", "created")
		filterArgs.Add("status", "exited")
	}

	if client.IncludeRestarting {
		filterArgs.Add("status", "restarting")
	}

	return filterArgs
}

func (client dockerClient) GetContainer(containerID t.ContainerID) (t.Container, error) {
	bg := context.Background()

	containerInfo, err := client.api.ContainerInspect(bg, string(containerID))
	if err != nil {
		return &Container{}, err
	}

	netType, netContainerId, found := strings.Cut(string(containerInfo.HostConfig.NetworkMode), ":")
	if found && netType == "container" {
		parentContainer, err := client.api.ContainerInspect(bg, netContainerId)
		if err != nil {
			log.WithFields(map[string]interface{}{
				"container":         containerInfo.Name,
				"error":             err,
				"network-container": netContainerId,
			}).Warnf("Unable to resolve network container: %v", err)

		} else {
			// Replace the container ID with a container name to allow it to reference the re-created network container
			containerInfo.HostConfig.NetworkMode = container.NetworkMode(fmt.Sprintf("container:%s", parentContainer.Name))
		}
	}

	imageInfo, err := client.api.ImageInspect(bg, containerInfo.Image)
	if err != nil {
		// Kept on the container rather than only logged here: without it the failure
		// resurfaces much later as a bare "no image info" with nothing pointing at
		// the inspect that actually failed.
		log.Warnf("Failed to retrieve container image info: %v", err)
		return &Container{containerInfo: &containerInfo, imageInfo: nil, imageInfoErr: err}, nil
	}

	return &Container{containerInfo: &containerInfo, imageInfo: &imageInfo}, nil
}

func (client dockerClient) StopContainer(c t.Container, timeout time.Duration) error {
	bg := context.Background()
	signal := c.StopSignal()
	if signal == "" {
		signal = defaultStopSignal
	}

	idStr := string(c.ID())
	shortID := c.ID().ShortID()

	if c.IsRunning() {
		log.Infof("Stopping %s (%s) with %s", c.Name(), shortID, signal)
		if err := client.api.ContainerKill(bg, idStr, signal); err != nil {
			return err
		}
	}

	if err := client.waitForContainerStop(c, timeout); err != nil {
		log.Warnf("Failed to confirm container %s stopped: %v", shortID, err)
	}

	if c.ContainerInfo().HostConfig.AutoRemove {
		log.Debugf("AutoRemove container %s, skipping ContainerRemove call.", shortID)
	} else {
		log.Debugf("Removing container %s", shortID)

		if err := client.api.ContainerRemove(bg, idStr, container.RemoveOptions{Force: true, RemoveVolumes: client.RemoveVolumes}); err != nil {
			if cerrdefs.IsNotFound(err) {
				log.Debugf("Container %s not found, skipping removal.", shortID)
				return nil
			}
			if !cerrdefs.IsConflict(err) {
				return err
			}
			// The daemon is already removing this container, which is what we asked
			// for. Treating that as a failed stop would make the caller skip the
			// recreate for a container that is about to disappear.
			log.Debugf("Removal of container %s already in progress, waiting for it.", shortID)
		}
	}

	// The daemon removes the container asynchronously in both cases -- on our
	// request above, or on its own for AutoRemove containers. Recreating before
	// that finishes fails with a 409 name conflict, so wait for it either way.
	if err := client.waitForContainerRemoval(c, removalTimeout(timeout)); err != nil {
		// Running out of budget is not the same as the removal failing: the daemon
		// took the request and finishes it on its own schedule. Keep that distinct
		// so the caller can still recreate rather than dropping the container.
		return fmt.Errorf("container %s (%s): %w", c.Name(), shortID, err)
	}

	return nil
}

func (client dockerClient) GetNetworkConfig(c t.Container) *network.NetworkingConfig {
	// VerifyConfiguration checks Config and HostConfig but not this one, and a
	// container inspected without network settings panicked the recreate.
	var endpoints map[string]*network.EndpointSettings
	if info := c.ContainerInfo(); info != nil && info.NetworkSettings != nil {
		endpoints = info.NetworkSettings.Networks
	}
	config := &network.NetworkingConfig{
		EndpointsConfig: endpoints,
	}

	for _, ep := range config.EndpointsConfig {
		aliases := make([]string, 0, len(ep.Aliases))
		cidAlias := c.ID().ShortID()

		// Remove the old container ID alias from the network aliases, as it would accumulate across updates otherwise
		for _, alias := range ep.Aliases {
			if alias == cidAlias {
				continue
			}
			aliases = append(aliases, alias)
		}

		ep.Aliases = aliases
	}
	return config
}

func (client dockerClient) StartContainer(c t.Container) (t.ContainerID, error) {
	bg := context.Background()
	config := c.GetCreateConfig()
	hostConfig := c.GetCreateHostConfig()
	networkConfig := client.GetNetworkConfig(c)

	// simpleNetworkConfig is a networkConfig with only 1 network.
	// see: https://github.com/docker/docker/issues/29265
	simpleNetworkConfig := func() *network.NetworkingConfig {
		oneEndpoint := make(map[string]*network.EndpointSettings)
		for k, v := range networkConfig.EndpointsConfig {
			oneEndpoint[k] = v
			// we only need 1
			break
		}
		return &network.NetworkingConfig{EndpointsConfig: oneEndpoint}
	}()

	name := c.Name()

	log.Infof("Creating %s", name)

	createdContainer, err := client.api.ContainerCreate(bg, config, hostConfig, simpleNetworkConfig, nil, name)
	if err != nil {
		return "", err
	}

	// Returned on failure too, so the caller can remove a half-created container.
	createdContainerID := t.ContainerID(createdContainer.ID)

	if !(hostConfig.NetworkMode.IsHost()) {

		for k := range simpleNetworkConfig.EndpointsConfig {
			err = client.api.NetworkDisconnect(bg, k, createdContainer.ID, true)
			if err != nil {
				return createdContainerID, err
			}
		}

		for k, v := range networkConfig.EndpointsConfig {
			err = client.api.NetworkConnect(bg, k, createdContainer.ID, v)
			if err != nil {
				return createdContainerID, err
			}
		}

	}

	if !c.IsRunning() && !client.ReviveStopped {
		return createdContainerID, nil
	}

	log.Debugf("Starting container %s (%s)", name, createdContainerID.ShortID())
	if err := client.api.ContainerStart(bg, createdContainer.ID, container.StartOptions{}); err != nil {
		return createdContainerID, err
	}
	return createdContainerID, nil

}

func (client dockerClient) RenameContainer(c t.Container, newName string) error {
	bg := context.Background()
	log.Debugf("Renaming container %s (%s) to %s", c.Name(), c.ID().ShortID(), newName)
	return client.api.ContainerRename(bg, string(c.ID()), newName)
}

func (client dockerClient) IsContainerStale(container t.Container, params t.UpdateParams) (stale bool, latestImage t.ImageID, err error) {
	ctx := context.Background()

	if container.IsNoPull(params) {
		log.Debugf("Skipping image pull.")
	} else if err := client.PullImage(ctx, container); err != nil {
		return false, container.SafeImageID(), err
	}

	return client.HasNewImage(ctx, container)
}

func (client dockerClient) HasNewImage(ctx context.Context, container t.Container) (hasNew bool, latestImage t.ImageID, err error) {
	// Same class as the label readers: a scan calls this for every container, so a
	// container the daemon returned without info panics the whole scan rather than
	// failing just that container.
	var currentImageID t.ImageID
	if info := container.ContainerInfo(); info != nil && info.ContainerJSONBase != nil {
		currentImageID = t.ImageID(info.Image)
	}
	imageName := container.ImageName()

	newImageInfo, err := client.api.ImageInspect(ctx, imageName)
	if err != nil {
		return false, currentImageID, err
	}

	newImageID := t.ImageID(newImageInfo.ID)
	if newImageID == currentImageID {
		log.Debugf("No new images found for %s", container.Name())
		return false, currentImageID, nil
	}

	log.Infof("Found new %s image (%s)", imageName, newImageID.ShortID())
	return true, newImageID, nil
}

// PullImage pulls the latest image for the supplied container, optionally skipping if it's digest can be confirmed
// to match the one that the registry reports via a HEAD request
func (client dockerClient) PullImage(ctx context.Context, container t.Container) error {
	containerName := container.Name()
	imageName := container.ImageName()

	fields := log.Fields{
		"image":     imageName,
		"container": containerName,
	}

	if strings.HasPrefix(imageName, "sha256:") {
		return fmt.Errorf("container uses a pinned image, and cannot be updated by dockwatch")
	}

	log.WithFields(fields).Debugf("Trying to load authentication credentials.")
	opts, err := registry.GetPullOptions(imageName)
	if err != nil {
		log.Debugf("Error loading authentication credentials %s", err)
		return err
	}
	if opts.RegistryAuth != "" {
		log.Debug("Credentials loaded")
	}

	log.WithFields(fields).Debugf("Checking if pull is needed")

	if match, err := digest.CompareDigest(ctx, container, opts.RegistryAuth); err != nil {
		headLevel := log.DebugLevel
		if client.WarnOnHeadPullFailed(container) {
			headLevel = log.WarnLevel
		}
		log.WithFields(fields).Logf(headLevel, "Could not do a head request for %q, falling back to regular pull.", imageName)
		log.WithFields(fields).Log(headLevel, "Reason: ", err)
	} else if match {
		log.Debug("No pull needed. Skipping image.")
		return nil
	} else {
		log.Debug("Digests did not match, doing a pull.")
	}

	log.WithFields(fields).Debugf("Pulling image")

	response, err := client.api.ImagePull(ctx, imageName, opts)
	if err != nil {
		log.Debugf("Error pulling image %s, %s", imageName, err)
		return err
	}

	defer response.Close()
	// The pull is aborted prematurely unless the response is consumed, which
	// checkPullResponse does -- except when it returns early on a reported failure,
	// where the pull has already failed and the Close below releases the connection.
	if err := checkPullResponse(response); err != nil {
		log.WithFields(fields).Error(err)
		return err
	}
	return nil
}

// checkPullResponse consumes a pull progress stream to completion, returning the
// first failure the daemon reported in it.
//
// ImagePull's return value only covers failures raised before the stream opens, so
// rate limits, registry 5xx and layer download failures are reported in-band. Left
// unread, they turn a failed pull into a silent success: the old local image is
// then inspected, found unchanged, and the container is reported as up to date.
func checkPullResponse(r io.Reader) error {
	decoder := json.NewDecoder(r)
	for {
		// errorDetail is the canonical field; the flat "error" has been deprecated
		// since API v1.4 and is documented as omitted in a future release. Docker's
		// own reader checks errorDetail first, so match that precedence rather than
		// depending on a field that is scheduled to disappear.
		var msg struct {
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
			Error string `json:"error"`
		}

		if err := decoder.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		if msg.ErrorDetail != nil && msg.ErrorDetail.Message != "" {
			return errors.New(msg.ErrorDetail.Message)
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}

func (client dockerClient) RemoveImageByID(id t.ImageID) error {
	log.Infof("Removing image %s", id.ShortID())

	items, err := client.api.ImageRemove(
		context.Background(),
		string(id),
		image.RemoveOptions{
			Force: true,
		})

	if log.IsLevelEnabled(log.DebugLevel) {
		deleted := strings.Builder{}
		untagged := strings.Builder{}
		for _, item := range items {
			if item.Deleted != "" {
				if deleted.Len() > 0 {
					deleted.WriteString(`, `)
				}
				deleted.WriteString(t.ImageID(item.Deleted).ShortID())
			}
			if item.Untagged != "" {
				if untagged.Len() > 0 {
					untagged.WriteString(`, `)
				}
				untagged.WriteString(t.ImageID(item.Untagged).ShortID())
			}
		}
		fields := log.Fields{`deleted`: deleted.String(), `untagged`: untagged.String()}
		log.WithFields(fields).Debug("Image removal completed")
	}

	return err
}

func (client dockerClient) ExecuteCommand(containerID t.ContainerID, command string, timeout int) (SkipUpdate bool, err error) {
	bg := context.Background()
	clog := log.WithField("containerID", containerID)

	// Create the exec
	execConfig := container.ExecOptions{
		Tty:    true,
		Detach: false,
		Cmd:    []string{"sh", "-c", command},
	}

	exec, err := client.api.ContainerExecCreate(bg, string(containerID), execConfig)
	if err != nil {
		return false, err
	}

	response, attachErr := client.api.ContainerExecAttach(bg, exec.ID, container.ExecStartOptions{
		Tty:    true,
		Detach: false,
	})
	if attachErr != nil {
		clog.Errorf("Failed to extract command exec logs: %v", attachErr)
	} else {
		// Close here rather than at the point of use: the ExecStart below returns
		// early on failure, and a hijacked connection closed by nobody is a leaked
		// fd every time that happens, in a process designed to run for months.
		defer response.Close()
	}

	// Run the exec
	execStartCheck := container.ExecStartOptions{Detach: false, Tty: true}
	err = client.api.ContainerExecStart(bg, exec.ID, execStartCheck)
	if err != nil {
		return false, err
	}

	var output string
	if attachErr == nil {
		var writer bytes.Buffer
		// Capped: a hook writing unbounded stdout was read entirely into memory.
		// The remainder still has to be drained -- stopping at the cap leaves the
		// hijacked connection's buffer full, the hook blocked in write(2), and the
		// exec never finishing.
		written, err := writer.ReadFrom(io.LimitReader(response.Reader, maxExecOutputBytes))
		if written >= maxExecOutputBytes {
			clog.Warnf("Command output exceeded %d bytes; truncating", maxExecOutputBytes)
			_, _ = io.Copy(io.Discard, response.Reader)
		}
		if err != nil {
			clog.Error(err)
		} else if written > 0 {
			output = strings.TrimSpace(writer.String())
		}
	}

	// Inspect the exec to get the exit code and print a message if the
	// exit code is not success.
	skipUpdate, err := client.waitForExecOrTimeout(bg, exec.ID, output, timeout)
	if err != nil {
		return true, err
	}

	return skipUpdate, nil
}

func (client dockerClient) waitForExecOrTimeout(bg context.Context, ID string, execOutput string, timeout int) (SkipUpdate bool, err error) {
	const ExTempFail = 75
	var ctx context.Context
	var cancel context.CancelFunc

	if timeout > 0 {
		ctx, cancel = context.WithTimeout(bg, time.Duration(timeout)*time.Minute)
		defer cancel()
	} else {
		ctx = bg
	}

	for {
		execInspect, err := client.api.ContainerExecInspect(ctx, ID)

		//goland:noinspection GoNilness
		log.WithFields(log.Fields{
			"exit-code":    execInspect.ExitCode,
			"exec-id":      execInspect.ExecID,
			"running":      execInspect.Running,
			"container-id": execInspect.ContainerID,
		}).Debug("Awaiting timeout or completion")

		if err != nil {
			return false, err
		}
		if execInspect.Running {
			time.Sleep(1 * time.Second)
			continue
		}
		if len(execOutput) > 0 {
			log.Infof("Command output:\n%v", execOutput)
		}

		if execInspect.ExitCode == ExTempFail {
			return true, nil
		}

		if execInspect.ExitCode > 0 {
			return false, fmt.Errorf("command exited with code %v  %s", execInspect.ExitCode, execOutput)
		}
		break
	}
	return false, nil
}

func (client dockerClient) waitForContainerStop(c t.Container, waitTime time.Duration) error {
	if waitTime <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitTime)
	defer cancel()

	waitCh, errCh := client.api.ContainerWait(ctx, string(c.ID()), container.WaitConditionNotRunning)
	select {
	case <-waitCh:
		return nil
	case err := <-errCh:
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		return err
	}
}

func (client dockerClient) waitForContainerRemoval(c t.Container, waitTime time.Duration) error {
	if waitTime <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitTime)
	defer cancel()

	waitCh, errCh := client.api.ContainerWait(ctx, string(c.ID()), container.WaitConditionRemoved)
	select {
	case <-waitCh:
		return nil
	case err := <-errCh:
		if cerrdefs.IsNotFound(err) {
			// Container already gone — that's the desired outcome
			return nil
		}
		// Our own budget running out is reported here as whatever the SDK wrapped
		// the cancellation in, so ask the context rather than trying to unwrap it.
		if ctx.Err() != nil {
			return ErrRemovalUnconfirmed
		}
		return err
	case <-ctx.Done():
		return ErrRemovalUnconfirmed
	}
}
