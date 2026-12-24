package actions_test

import (
	"errors"
	"strings"
	"time"

	dockerContainer "github.com/docker/docker/api/types/container"
	"github.com/fugginold/dockwatch/internal/actions"
	"github.com/fugginold/dockwatch/pkg/types"

	. "github.com/fugginold/dockwatch/internal/actions/mocks"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
)

var _ = Describe("the dockwatch container name", func() {
	const randomName = "/KaBiWJjQLeNfdWZVKDnEIhuwltRPsThX"
	now := time.Now()

	instance := func(id string, name string, created time.Time) types.Container {
		return CreateMockContainerWithConfig(id, name, "dockwatch:latest", true, false, created,
			&dockerContainer.Config{
				Image:  "dockwatch:latest",
				Labels: map[string]string{"io.github.fugginold.dockwatch": "true"},
			})
	}

	When("updating itself", func() {
		It("should hand its name to the replacement", func() {
			data := &TestData{Containers: []types.Container{instance("self", "/dockwatch", now)}}
			_, err := actions.Update(CreateMockClient(data, false, false), types.UpdateParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(data.StartedContainers).To(Equal([]string{"/dockwatch"}))
			Expect(data.Renames).To(HaveLen(1))
			Expect(data.StoppedContainers).To(BeEmpty())
		})

		It("should keep its name when restarts are disabled", func() {
			data := &TestData{Containers: []types.Container{instance("self", "/dockwatch", now)}}
			_, err := actions.Update(CreateMockClient(data, false, false), types.UpdateParams{NoRestart: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(data.Renames).To(BeEmpty())
		})

		It("should take its name back when the replacement fails to start", func() {
			replacement := instance("failed-replacement", "/replacement", now)
			data := &TestData{
				Containers:  []types.Container{instance("self", "/dockwatch", now), replacement},
				Staleness:   map[string]bool{"/replacement": false},
				StartErrors: map[string]error{"/dockwatch": errors.New("start failed")},
			}
			_, err := actions.Update(CreateMockClient(data, false, false), types.UpdateParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(data.StoppedContainers).To(Equal([]types.ContainerID{"failed-replacement"}))
			Expect(data.Renames).To(HaveLen(2))
			Expect(data.Renames[1]).To(Equal("self -> dockwatch"))
		})
	})

	When("cleaning up multiple instances", func() {
		It("should move the proper name to a kept instance with a temporary name", func() {
			data := &TestData{Containers: []types.Container{
				instance("newest", randomName, now),
				instance("older", "/dockwatch", now.Add(-time.Hour)),
			}}
			Expect(actions.CheckForMultipleDockwatchInstances(CreateMockClient(data, false, false), false, "")).To(Succeed())
			Expect(data.StoppedContainers).To(Equal([]types.ContainerID{"older"}))
			Expect(data.Renames).To(HaveLen(2))
			Expect(strings.HasPrefix(data.Renames[0], "older -> ")).To(BeTrue())
			Expect(data.Renames[1]).To(Equal("newest -> dockwatch"))
		})

		It("should not rename anything after a normal self-update", func() {
			data := &TestData{Containers: []types.Container{
				instance("older", randomName, now.Add(-time.Hour)),
				instance("newest", "/dockwatch", now),
			}}
			Expect(actions.CheckForMultipleDockwatchInstances(CreateMockClient(data, false, false), false, "")).To(Succeed())
			Expect(data.StoppedContainers).To(Equal([]types.ContainerID{"older"}))
			Expect(data.Renames).To(BeEmpty())
		})
	})
})
