package client

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/compose/v2/pkg/progress"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/docker/docker/pkg/stringid"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/psviderski/uncloud/api/pb"
	cliprogress "github.com/psviderski/uncloud/internal/cli/progress"
	"github.com/psviderski/uncloud/pkg/api"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ListImages returns a list of images on specified machines in the cluster. If no machines are specified in the filter,
// it lists images on all machines.
func (cli *Client) ListImages(ctx context.Context, filter api.ImageFilter) ([]api.MachineImages, error) {
	opts := image.ListOptions{All: true, Manifests: true}
	if filter.Name != "" {
		opts.Filters = filters.NewArgs(
			filters.Arg("reference", filter.Name),
		)
	}

	optsBytes, err := json.Marshal(opts)
	if err != nil {
		return nil, fmt.Errorf("marshal options: %w", err)
	}

	return onMachines(ctx, cli, filter.Machines, func(ctx context.Context) (api.Images, error) {
		resp, err := cli.Docker.GRPCClient.ListImages(ctx, &pb.ListImagesRequest{Options: optsBytes})
		if err != nil {
			return api.Images{}, err
		}
		inventory := api.Images{ContainerdStore: resp.ContainerdStore}
		if len(resp.Images) > 0 {
			err = json.Unmarshal(resp.Images, &inventory.Images)
		}
		return inventory, err
	})
}

// RemoveImage removes one exact image name or ID on the selected machines with protection of used references.
// Results include the outcome of removing an image on each machine.
//
// An absent image on some machines is normal if removal succeeds on at least one machine. If every selected machine
// reports NotFound, the returned error is api.ErrNotFound. Other machine failures are combined, with successful
// results still returned.
func (cli *Client) RemoveImage(
	ctx context.Context, imageNameOrID string, opts api.RemoveImageOptions,
) ([]api.MachineImageRemoval, error) {
	if strings.TrimSpace(imageNameOrID) == "" {
		return nil, errors.New("image name or ID is required")
	}

	results, err := onMachines(ctx, cli, opts.Machines, func(ctx context.Context) ([]image.DeleteResponse, error) {
		resp, err := cli.Docker.GRPCClient.RemoveImage(ctx, &pb.RemoveImageRequest{Id: imageNameOrID, PruneChildren: true})
		if err != nil {
			return nil, err
		}
		var removed []image.DeleteResponse
		for _, r := range resp.Results {
			removed = append(removed, image.DeleteResponse{Deleted: r.Deleted, Untagged: r.Untagged})
		}
		return removed, nil
	})
	if err != nil {
		return results, err
	}

	pw := progress.ContextWriter(ctx)
	var errs []error
	notFoundCount := 0
	for _, result := range results {
		eventID := cliprogress.ImageEventID(imageNameOrID, result.Machine.Name)
		if err := result.Err; err != nil {
			event := progress.NewEvent(eventID, progress.Done, "Not found")
			if status.Code(err) == codes.NotFound {
				notFoundCount++
			} else {
				errs = append(errs, fmt.Errorf("machine '%s': %w", result.Machine.Name, err))
				event.Status = progress.Error
				event.StatusText = status.Convert(err).Message()
			}
			pw.Event(event)
			continue
		}

		// An unnamed image can return Deleted without Untagged. Use the requested name or ID as its row fallback.
		deleted := false
		for _, removal := range result.Value {
			if removal.Untagged != "" {
				eventID = cliprogress.ImageEventID(removal.Untagged, result.Machine.Name)
				pw.Event(progress.NewEvent(eventID, progress.Done, "Untagged"))
			}
			if removal.Deleted != "" && !deleted {
				// Docker reports the deletion of the selected image before any pruned parents or released layers.
				// Only that first deletion updates the last untagged row marking the image as Removed.
				deleted = true
				pw.Event(progress.NewEvent(eventID, progress.Done,
					fmt.Sprintf("Removed (%s)", stringid.TruncateID(removal.Deleted))))
			}
		}
	}

	if err = errors.Join(errs...); err != nil {
		return results, err
	}
	if notFoundCount == len(results) {
		return results, api.ErrNotFound
	}

	return results, nil
}

// TODO: move PushImageOptions to api package and include PushImage in ImageClient interface.
type PushImageOptions struct {
	// AllMachines pushes the image to all machines in the cluster. Takes precedence over Machines field.
	AllMachines bool
	// Machines is a list of machine names or IDs to push the image to. If empty and AllMachines is false,
	// pushes to the machine the client is connected to.
	Machines []string
	// Platform to push for a multi-platform image. Local Docker must use containerd image store
	// to support multi-platform images.
	Platform *ocispec.Platform
}

// PushImage pushes a local Docker image to the specified machines. If no machines are specified,
// it pushes to the machine the client is connected to.
func (cli *Client) PushImage(ctx context.Context, image string, opts PushImageOptions) error {
	targets := opts.Machines
	if opts.AllMachines {
		targets = nil
	} else if len(targets) == 0 {
		connected, err := cli.ObservationsClient.InspectMachine(ctx, nil)
		if err != nil {
			return fmt.Errorf("inspect connected machine: %w", err)
		}
		targets = []string{connected.Machine.Id}
	}
	machines, err := cli.conn.resolve(ctx, targets)
	if err != nil {
		return fmt.Errorf("list machines: %w", err)
	}

	local, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return fmt.Errorf("create Docker client: %w", err)
	}
	defer local.Close()
	var saveOpts []dockerclient.ImageSaveOption
	if opts.Platform != nil {
		saveOpts = append(saveOpts, dockerclient.ImageSaveWithPlatforms(*opts.Platform))
	}
	// Docker save exports every tag for a bare repository. Push only the default tag.
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return err
	}
	name := reference.FamiliarString(reference.TagNameOnly(ref))
	pw := progress.ContextWriter(ctx)
	pw.Event(progress.NewEvent(name, progress.Working, "Saving local image"))
	archive, err := local.ImageSave(ctx, []string{name}, saveOpts...)
	if err != nil {
		return fmt.Errorf("save local image %q: %w", name, err)
	}
	defer archive.Close()
	file, err := os.CreateTemp("", "uncloud-image-*")
	if err != nil {
		return err
	}
	// Upload from the open descriptor. A killed CLI must not leave the
	// entire export behind on systems that allow unlinking open files.
	if err := os.Remove(file.Name()); err != nil {
		defer os.Remove(file.Name())
	}
	defer file.Close()
	size, err := io.Copy(file, archive)
	if err != nil {
		return fmt.Errorf("write image archive: %w", err)
	}

	blobs := indexImageBlobs(io.NewSectionReader(file, 0, size))
	pw.Event(progress.NewEvent(name, progress.Done, "Saved"))

	// Each target reads at its own pace. Keep only a few uploads in flight.
	var uploads errgroup.Group
	uploads.SetLimit(4)
	errs := make([]error, len(machines))
	for i, member := range machines {
		uploads.Go(func() error {
			m := member.Machine
			id := cliprogress.ImageEventID(name, m.Name)
			pw.Event(progress.NewEvent(id, progress.Working, "Pushing"))
			if err := cli.pushArchive(MachineContext(ctx, m.Id), file, size, blobs); err != nil {
				pw.Event(progress.NewEvent(id, progress.Error, err.Error()))
				errs[i] = fmt.Errorf("push image to machine %q: %w", m.Name, err)
			} else {
				pw.Event(progress.NewEvent(id, progress.Done, "Pushed"))
			}
			return nil
		})
	}
	uploads.Wait()
	return errors.Join(errs...)
}

type imageBlob struct {
	digest     string
	start, end int64
}

// Index whole tar members, including extended headers and 512-byte padding.
// tar.Reader seeks past the layer data on the shared export.
func indexImageBlobs(archive *io.SectionReader) []imageBlob {
	tr := tar.NewReader(archive)
	var blobs []imageBlob
	var start int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return blobs
		}
		if err != nil {
			return nil
		}
		offset, _ := archive.Seek(0, io.SeekCurrent)
		end := offset + ((header.Size+511)/512)*512
		if hash, ok := strings.CutPrefix(header.Name, "blobs/sha256/"); ok && header.Typeflag == tar.TypeReg {
			d := digest.NewDigestFromEncoded(digest.SHA256, hash)
			if d.Validate() == nil {
				blobs = append(blobs, imageBlob{d.String(), start, end})
			}
		}
		start = end
	}
}

func (cli *Client) pushArchive(ctx context.Context, file io.ReaderAt, size int64, blobs []imageBlob) error {
	conn, err := cli.conn.machine(ctx)
	if err != nil {
		return err
	}
	full := io.NewSectionReader(file, 0, size)
	if len(blobs) == 0 {
		return conn.loadImage(ctx, full)
	}
	offer := &pb.ImageBlobs{}
	for _, b := range blobs {
		offer.Digests = append(offer.Digests, b.digest)
	}
	resp, err := pb.NewDockerClient(conn).PresentImageBlobs(ctx, offer)
	if err != nil && status.Code(err) != codes.Unimplemented {
		return err
	}
	if len(resp.GetDigests()) == 0 {
		return conn.loadImage(ctx, full)
	}
	present := make(map[string]bool, len(resp.Digests))
	for _, d := range resp.Digests {
		present[d] = true
	}
	var parts []io.Reader
	var start int64
	for _, b := range blobs {
		if present[b.digest] {
			parts = append(parts, io.NewSectionReader(file, start, b.start-start))
			start = b.end
		}
	}
	parts = append(parts, io.NewSectionReader(file, start, size-start))
	err = conn.loadImage(ctx, io.MultiReader(parts...))
	// Docker may have garbage-collected a blob between the probe and the load.
	if err != nil && ctx.Err() == nil && !dockerclient.IsErrConnectionFailed(err) {
		return conn.loadImage(ctx, full)
	}
	return err
}

func (c *machineConn) loadImage(ctx context.Context, archive io.Reader) error {
	resp, err := c.engine.ImageLoad(ctx, archive, dockerclient.ImageLoadWithQuiet(true))
	if err != nil {
		return fmt.Errorf("load image: %w", err)
	}
	defer resp.Body.Close()
	return checkLoad(resp.Body)
}

// Docker may report an unpack failure as plain progress after "Loaded image".
func checkLoad(body io.Reader) error {
	decoder := json.NewDecoder(body)
	for {
		var msg jsonmessage.JSONMessage
		err := decoder.Decode(&msg)
		if err == io.EOF && decoder.InputOffset() > 0 {
			return nil
		}
		if err != nil {
			return fmt.Errorf("decode Docker load response: %w", err)
		}
		if msg.Error != nil {
			return msg.Error
		}
		if msg.ErrorMessage != "" {
			return errors.New(msg.ErrorMessage)
		}
		if strings.HasPrefix(strings.TrimSpace(msg.Stream), "Error unpacking image") {
			return errors.New(strings.TrimSpace(msg.Stream))
		}
	}
}
