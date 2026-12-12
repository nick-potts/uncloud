package api

import (
	"github.com/docker/docker/api/types/image"
)

// Images describes the Docker image store on one owner.
type Images struct {
	Images          []image.Summary
	ContainerdStore bool
}

type MachineImages = Result[Images]

// ImageFilter defines criteria to filter images in ListImages.
type ImageFilter struct {
	// Machines filters images to those present on the specified machines (names or IDs).
	// If empty, it matches images on all machines.
	Machines []string
	// Name filters images by name (with or without tag). Accepts a wildcard pattern.
	// If empty, it matches all image names.
	Name string
}

// RemoveImageOptions defines options for removing an image from cluster machines.
type RemoveImageOptions struct {
	// Machines selects machines to remove the image from (names or IDs). If empty, all cluster machines are selected.
	Machines []string
}

// MachineImageRemoval contains the outcome of removing an image on one machine.
type MachineImageRemoval = Result[[]image.DeleteResponse]
