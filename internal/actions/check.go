package actions

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fugginold/dockwatch/internal/util"
	"github.com/fugginold/dockwatch/pkg/container"
	"github.com/fugginold/dockwatch/pkg/filters"
	"github.com/fugginold/dockwatch/pkg/sorter"
	"github.com/fugginold/dockwatch/pkg/types"

	log "github.com/sirupsen/logrus"
)

// CheckForSanity makes sure everything is sane before starting
func CheckForSanity(client container.Client, filter types.Filter, rollingRestarts bool) error {
	log.Debug("Making sure everything is sane before starting")

	if rollingRestarts {
		containers, err := client.ListContainers(filter)
		if err != nil {
			return err
		}
		for _, c := range containers {
			if len(c.Links()) > 0 {
				return fmt.Errorf(
					"%q is depending on at least one other container. This is not compatible with rolling restarts",
					c.Name(),
				)
			}
		}
	}
	return nil
}

// CheckForMultipleDockwatchInstances will ensure that there are not multiple instances of the
// dockwatch running simultaneously. If multiple dockwatch containers are detected, this function
// will stop and remove all but the most recently started container. This behaviour can be bypassed
// if a scope UID is defined.
func CheckForMultipleDockwatchInstances(client container.Client, cleanup bool, scope string) error {
	filter := filters.DockwatchContainersFilter
	if scope != "" {
		filter = filters.FilterByScope(scope, filter)
	}
	containers, err := client.ListContainers(filter)

	if err != nil {
		return err
	}

	if len(containers) <= 1 {
		log.Debug("There are no additional dockwatch containers")
		return nil
	}

	log.Info("Found multiple running dockwatch instances. Cleaning up.")
	return cleanupExcessDockwatchs(containers, client, cleanup)
}

// reclaimName moves the proper container name to the instance being kept if that one is
// stuck with a temporary self-update name. It runs before anything is stopped because
// the instance doing the cleanup can be among those being stopped. Failing to rename is
// only logged: a wrong name must not keep dockwatch from starting.
func reclaimName(keep types.Container, excess []types.Container, client container.Client) {
	if !util.IsRandName(keep.Name()) {
		return
	}

	// Sorted by creation date, so walk backwards to prefer the most recent name.
	for i := len(excess) - 1; i >= 0; i-- {
		old := excess[i]
		if util.IsRandName(old.Name()) {
			continue
		}

		name := strings.TrimPrefix(old.Name(), "/")
		if err := client.RenameContainer(old, util.RandName()); err != nil {
			log.WithError(err).Warnf("Could not free the container name %s", name)
			return
		}
		if err := client.RenameContainer(keep, name); err != nil {
			log.WithError(err).Warnf("Could not restore the container name %s", name)
			return
		}
		log.Infof("Restored the container name %s", name)
		return
	}
}

func cleanupExcessDockwatchs(containers []types.Container, client container.Client, cleanup bool) error {
	var stopErrors int

	sort.Sort(sorter.ByCreated(containers))
	allContainersExceptLast := containers[0 : len(containers)-1]

	reclaimName(containers[len(containers)-1], allContainersExceptLast, client)

	for _, c := range allContainersExceptLast {
		if err := client.StopContainer(c, 10*time.Minute); err != nil {
			// logging the original here as we're just returning a count
			log.WithError(err).Error("Could not stop a previous dockwatch instance.")
			stopErrors++
			continue
		}

		if cleanup {
			if err := client.RemoveImageByID(c.ImageID()); err != nil {
				log.WithError(err).Warning("Could not cleanup dockwatch images, possibly because of other dockwatchs instances in other scopes.")
			}
		}
	}

	if stopErrors > 0 {
		return fmt.Errorf("%d errors while stopping dockwatch containers", stopErrors)
	}

	return nil
}
