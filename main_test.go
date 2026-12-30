package main_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/pygmystack/pygmy/internal/runtime/docker/internals"
	"github.com/pygmystack/pygmy/internal/runtime/docker/internals/containers"
	"github.com/pygmystack/pygmy/internal/runtime/docker/internals/images"
)

const (
	dindContainerName = "exampleTestContainer"
)

var (
	dindID string
)

type config struct {
	name               string
	configpath         string
	endpoints          []string
	images             []string
	services           []string
	servicewithports   []string
	skipendpointchecks bool
}

// setup is a configurable pipeline which allows different configurations to
// run to keep the consistency for as many tests as are required.
func setup(t *testing.T, config *config) {

	cli, ctx, err := internals.NewClient()
	if err != nil {
		t.Fatal(err)
	}

	version, err := cli.ServerVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}

	binaryReference := fmt.Sprintf("pygmy-%v-%v", version.Os, version.Arch)
	buildsDir := prepareBuildsDir(t, binaryReference, version.Os, version.Arch)

	currentWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	examplesDir := filepath.Join(currentWorkingDirectory, "examples")

	var cleanCmd = fmt.Sprintf("/builds/%v clean", binaryReference)
	var statusCmd = fmt.Sprintf("/builds/%v status", binaryReference)
	var upCmd = fmt.Sprintf("/builds/%v up", binaryReference)
	var downCmd = fmt.Sprintf("/builds/%v down", binaryReference)

	if config.configpath != "" {
		cleanCmd = fmt.Sprintf("/builds/%v clean --config %v", binaryReference, config.configpath)
		statusCmd = fmt.Sprintf("/builds/%v status --config %v", binaryReference, config.configpath)
		upCmd = fmt.Sprintf("/builds/%v up --config %v", binaryReference, config.configpath)
		downCmd = fmt.Sprintf("/builds/%v down --config %v", binaryReference, config.configpath)
	}

	Convey("Pygmy Application Test: "+config.name, t, func() {

		Convey("Provision environment", func() {
			Convey("Image pulled", func() {
				if _, e := cli.ImageInspect(ctx, "docker:dind"); e != nil {
					_, e = images.Pull(ctx, cli, "library/docker:dind")
					So(e, ShouldBeNil)
				}
			})

			Convey("Container created", func() {
				// Remove any container left behind by a previous run.
				_ = containers.Kill(ctx, cli, dindContainerName)
				_ = containers.Remove(ctx, cli, dindContainerName)

				x, err := containers.Create(ctx, cli, dindContainerName, container.Config{
					Image: "docker:dind",
				}, container.HostConfig{
					AutoRemove: false,
					Binds: []string{
						fmt.Sprintf("%v:/builds", buildsDir),
						fmt.Sprintf("%v:/examples", examplesDir),
					},
					Privileged: true,
				}, network.NetworkingConfig{})
				So(err, ShouldBeNil)

				dindID = x.ID
				So(dindID, ShouldNotEqual, "")
			})

			Convey("Container started", func() {
				err := containers.Start(ctx, cli, dindContainerName, container.StartOptions{})
				So(err, ShouldEqual, nil)
			})
		})

		Convey("Populating Daemon", func() {

			Convey("Container has started the daemon", func() {
				var d []byte
				for i := 0; i < 60; i++ {
					d, _ = containers.Exec(ctx, cli, dindContainerName, "docker info")
					if strings.Contains(string(d), "Server Version") {
						break
					}
					time.Sleep(time.Second)
				}
				So(string(d), ShouldContainSubstring, "Server Version")
			})

			for _, image := range config.images {
				Convey("Loading "+image, func() {
					if _, e := cli.ImageInspect(ctx, image); e != nil {
						_, e = images.Pull(ctx, cli, image)
						So(e, ShouldBeNil)
					}
					So(saveImage(ctx, cli, image, filepath.Join(buildsDir, "image.tar")), ShouldBeNil)
					d, _ := containers.Exec(ctx, cli, dindContainerName, "docker load -i /builds/image.tar")
					So(string(d), ShouldContainSubstring, "Loaded image")
				})
			}
		})

		Convey("Application Tests", func() {

			Convey("Container has configuration file ("+config.configpath+")", func() {
				d, _ := containers.Exec(ctx, cli, dindContainerName, "stat "+config.configpath)
				if config.configpath == "" {
					SkipSo(string(d), ShouldContainSubstring, config.configpath)
				} else {
					So(string(d), ShouldContainSubstring, config.configpath)
				}
			})

			Convey("Container has compiled binary from host", func() {
				d, _ := containers.Exec(ctx, cli, dindContainerName, fmt.Sprintf("stat /builds/%v", binaryReference))
				So(string(d), ShouldContainSubstring, fmt.Sprintf("/builds/%v", binaryReference))
			})

			d, _ := containers.Exec(ctx, cli, dindContainerName, fmt.Sprintf("/builds/%v", binaryReference))
			Convey("Container can run pygmy", func() {
				So(string(d), ShouldContainSubstring, "local containers for local development")
			})

			// While it's safe, we should clean the environment.
			_, e := containers.Exec(ctx, cli, dindContainerName, cleanCmd)
			if e != nil {
				fmt.Println(e)
			}

			Convey("Default ports are not allocated", func() {
				g, _ := containers.Exec(ctx, cli, dindContainerName, statusCmd)
				for _, service := range config.servicewithports {
					So(string(g), ShouldContainSubstring, service+" is able to start")
				}
			})

			Convey("Pygmy started", func() {
				d, _ = containers.Exec(ctx, cli, dindContainerName, upCmd)
				if config.configpath != "" {
					So(string(d), ShouldContainSubstring, "Using config file: "+config.configpath)
				}
				for _, service := range config.services {
					So(string(d), ShouldContainSubstring, "Successfully started "+service)
				}
			})

			Convey("Endpoints are serving", func() {
				d, _ = containers.Exec(ctx, cli, dindContainerName, statusCmd)
				for _, endpoint := range config.endpoints {
					if config.skipendpointchecks {
						SkipSo(string(d), ShouldNotContainSubstring, "! "+endpoint)
					} else {
						So(string(d), ShouldNotContainSubstring, "! "+endpoint)
					}
				}
			})
		})

		Convey("Environment Cleanup", func() {
			Convey("Pygmy has cleaned the environment", func() {

				_, e := containers.Exec(ctx, cli, dindContainerName, downCmd)
				So(e, ShouldBeNil)
				_, e = containers.Exec(ctx, cli, dindContainerName, cleanCmd)
				So(e, ShouldBeNil)
				d, _ := containers.Exec(ctx, cli, dindContainerName, statusCmd)
				for _, service := range config.services {
					So(string(d), ShouldContainSubstring, service+" is not running")
				}
				So(e, ShouldBeNil)
			})
			// System prune container...
			Convey("Removing DinD Container", func() {
				err := containers.Kill(ctx, cli, dindContainerName)
				So(err, ShouldBeNil)
				err = containers.Remove(ctx, cli, dindContainerName)
				So(err, ShouldBeNil)
			})
		})
	})
}

// prepareBuildsDir will compile pygmy for the given platform.
func prepareBuildsDir(t *testing.T, binaryReference, goos, goarch string) string {
	t.Helper()

	tempBuildsDir := prepareTempDir(t, "pygmy-builds-")

	build := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(tempBuildsDir, binaryReference), ".")
	build.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}

	return tempBuildsDir
}

// saveImage will export an image from the host daemon to a tarball.
func saveImage(ctx context.Context, cli *client.Client, image, path string) error {
	reader, err := cli.ImageSave(ctx, []string{image})
	if err != nil {
		return err
	}
	defer func(reader io.ReadCloser) {
		err := reader.Close()
		if err != nil {
			fmt.Println(err)
		}
	}(reader)

	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func(file *os.File) {
		err := file.Close()
		if err != nil {
			fmt.Println(err)
		}
	}(file)

	_, err = io.Copy(file, reader)
	return err
}

// prepareTempDir will create a temporary directory
func prepareTempDir(t *testing.T, pattern string) string {
	t.Helper()

	currentWorkingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	tempDir, err := os.MkdirTemp(currentWorkingDirectory, "."+pattern)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = os.RemoveAll(tempDir)
	})

	return tempDir
}

// TestDefault will test an environment with no additional configuration.
func TestDefault(t *testing.T) {
	configuration := &config{
		name:               "default",
		configpath:         "/examples/pygmy.basic.yml",
		endpoints:          []string{"docker.amazee.io/stats", "mailhog.docker.amazee.io"},
		images:             []string{"pygmystack/haproxy", "pygmystack/dnsmasq", "pygmystack/mailhog", "pygmystack/ssh-agent", "mbentley/cowsay"},
		services:           []string{"amazeeio-haproxy", "amazeeio-dnsmasq", "amazeeio-mailhog"},
		servicewithports:   []string{"amazeeio-haproxy", "amazeeio-mailhog"},
		skipendpointchecks: false,
	}
	setup(t, configuration)
}

// TestCustom will test a highly customised environment.
func TestCustom(t *testing.T) {
	configuration := &config{
		name:               "custom",
		configpath:         "/examples/pygmy.complex.yml",
		endpoints:          []string{"traefik.docker.amazee.io", "mailhog.docker.amazee.io", "http://phpmyadmin.docker.amazee.io"},
		images:             []string{"pygmystack/ssh-agent", "pygmystack/mailhog", "library/phpmyadmin", "library/traefik:v2.1.3"},
		services:           []string{"unofficial-traefik-2", "unofficial-phpmyadmin", "amazeeio-mailhog"},
		servicewithports:   []string{"amazeeio-mailhog", "unofficial-phpmyadmin", "unofficial-traefik-2"},
		skipendpointchecks: false,
	}
	setup(t, configuration)
}
