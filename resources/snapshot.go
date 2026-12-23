package resources

import (
	"context"
	"fmt"
	"strings"

	"github.com/incsteps/pulumi-provider-multipass/internal/multipass"
	p "github.com/pulumi/pulumi-go-provider"
	"github.com/pulumi/pulumi-go-provider/infer"
)

// SnapshotArgs are the inputs for the Snapshot resource.
type SnapshotArgs struct {
	InstanceName string `pulumi:"instanceName"`
	SnapshotName string `pulumi:"snapshotName"`
	Comment      string `pulumi:"comment,optional"`
}

// SnapshotState is the full output state for the Snapshot resource.
type SnapshotState struct {
	SnapshotArgs
	CreatedAt string `pulumi:"createdAt"`
	Parent    string `pulumi:"parent"`
	Size      string `pulumi:"size"`
}

// Snapshot is the resource controller for Multipass VM snapshots.
type Snapshot struct{}

var _ infer.CustomResource[SnapshotArgs, SnapshotState] = (*Snapshot)(nil)
var _ infer.CustomRead[SnapshotArgs, SnapshotState] = (*Snapshot)(nil)
var _ infer.CustomDelete[SnapshotState] = (*Snapshot)(nil)
var _ infer.CustomDiff[SnapshotArgs, SnapshotState] = (*Snapshot)(nil)
var _ infer.Annotated = (*Snapshot)(nil)

func (s *Snapshot) Annotate(a infer.Annotator) {
	a.Describe(s, "A snapshot of a Multipass virtual machine instance.")
}

func (a SnapshotArgs) applyDefaults() SnapshotArgs {
	return a
}

// Create takes a snapshot. On macOS (QEMU backend) Multipass requires the
// instance to be stopped first; on Linux (LXD) live snapshots are supported.
// We stop → snapshot → restart so the resource works on both platforms.
func (s *Snapshot) Create(
	ctx context.Context, req infer.CreateRequest[SnapshotArgs],
) (infer.CreateResponse[SnapshotState], error) {

	inputs := req.Inputs.applyDefaults()

	if req.DryRun {
		return infer.CreateResponse[SnapshotState]{
			ID:     req.Name,
			Output: SnapshotState{SnapshotArgs: inputs},
		}, nil
	}

	cfg := infer.GetConfig[Config](ctx)
	client := multipass.NewClient(cfg.MultipassBin)

	// Check current state — only stop if Running.
	info, err := client.Info(ctx, inputs.InstanceName)
	if err != nil {
		return infer.CreateResponse[SnapshotState]{}, fmt.Errorf("checking instance state before snapshot: %w", err)
	}
	wasRunning := info != nil && info.State == "Running"

	if wasRunning {
		if err := client.Stop(ctx, inputs.InstanceName); err != nil {
			return infer.CreateResponse[SnapshotState]{}, fmt.Errorf("stopping instance %s before snapshot: %w",
				inputs.InstanceName, err)
		}
	}

	snapErr := client.Snapshot(ctx, multipass.SnapshotArgs{
		InstanceName: inputs.InstanceName,
		SnapshotName: inputs.SnapshotName,
		Comment:      inputs.Comment,
	})

	// Always restart if we stopped it, even on snapshot failure.
	if wasRunning {
		if startErr := client.Start(ctx, inputs.InstanceName); startErr != nil {
			// Log start failure but surface snapshot error if both failed.
			if snapErr != nil {
				return infer.CreateResponse[SnapshotState]{}, fmt.Errorf("snapshot failed (%w); also failed to restart: %v",
					snapErr, startErr)
			}
			return infer.CreateResponse[SnapshotState]{}, fmt.Errorf("snapshot succeeded but failed to restart %s: %w",
				inputs.InstanceName, startErr)
		}
	}

	if snapErr != nil {
		// Idempotent create: adopt an existing snapshot rather than failing.
		// This handles ~provider diffs that trigger replacement during development.
		if strings.Contains(snapErr.Error(), "already exists") {
			snapErr = nil
		} else {
			return infer.CreateResponse[SnapshotState]{}, fmt.Errorf("creating snapshot %s on %s: %w",
				inputs.SnapshotName, inputs.InstanceName, snapErr)
		}
	}

	snaps, err := client.InfoSnapshots(ctx, inputs.InstanceName)
	if err != nil {
		return infer.CreateResponse[SnapshotState]{}, err
	}

	state := SnapshotState{SnapshotArgs: inputs}
	for _, snap := range snaps {
		if snap.Name == inputs.SnapshotName {
			state.CreatedAt = snap.Created
			state.Parent = snap.Parent
			state.Size = snap.Size
			break
		}
	}
	return infer.CreateResponse[SnapshotState]{ID: req.Name, Output: state}, nil
}

// Read refreshes snapshot state.
func (i *Snapshot) Read(
	ctx context.Context, req infer.ReadRequest[SnapshotArgs, SnapshotState],
) (infer.ReadResponse[SnapshotArgs, SnapshotState], error) {
	cfg := infer.GetConfig[Config](ctx)
	client := multipass.NewClient(cfg.MultipassBin)

	inputs := req.Inputs
	snaps, err := client.InfoSnapshots(ctx, inputs.SnapshotName)
	if err != nil {
		return infer.ReadResponse[SnapshotArgs, SnapshotState]{}, fmt.Errorf("reading snapshots for %s: %w", inputs.SnapshotName, err)
	}

	for _, snap := range snaps {
		if snap.Name == inputs.SnapshotName {
			newState := SnapshotState{
				SnapshotArgs: inputs,
				CreatedAt:    snap.Created,
				Parent:       snap.Parent,
				Size:         snap.Size,
			}
			return infer.ReadResponse[SnapshotArgs, SnapshotState]{
				ID:     req.ID,
				Inputs: req.Inputs,
				State:  newState,
			}, nil
		}
	}

	// Not found — signal by returning empty ID.
	return infer.ReadResponse[SnapshotArgs, SnapshotState]{
		ID:     req.ID,
		Inputs: req.Inputs,
		State:  SnapshotState{},
	}, nil
}

// Delete removes a snapshot.
// On macOS (QEMU) the instance must be stopped before snapshot deletion;
// we stop → delete → restart, mirroring the Create behaviour.
func (i *Snapshot) Delete(ctx context.Context, req infer.DeleteRequest[SnapshotState]) (infer.DeleteResponse, error) {
	cfg := infer.GetConfig[Config](ctx)
	client := multipass.NewClient(cfg.MultipassBin)

	info, err := client.Info(ctx, req.ID)
	if err != nil {
		return infer.DeleteResponse{}, fmt.Errorf("checking instance state before snapshot delete: %w", err)
	}
	wasRunning := info != nil && info.State == "Running"

	if wasRunning {
		if err := client.Stop(ctx, req.ID); err != nil {
			return infer.DeleteResponse{}, fmt.Errorf("stopping instance %s before snapshot delete: %w",
				req.ID, err)
		}
	}

	delErr := client.DeleteSnapshot(ctx, req.State.InstanceName, req.State.SnapshotName)

	if wasRunning {
		if startErr := client.Start(ctx, req.ID); startErr != nil {
			if delErr != nil {
				return infer.DeleteResponse{}, fmt.Errorf("snapshot delete failed (%w); also failed to restart: %v",
					delErr, startErr)
			}
			return infer.DeleteResponse{}, fmt.Errorf("snapshot deleted but failed to restart %s: %w",
				req.ID, startErr)
		}
	}

	if delErr != nil {
		return infer.DeleteResponse{}, fmt.Errorf("deleting snapshot %s on %s: %w",
			req.State.SnapshotName, req.State.InstanceName, delErr)
	}
	return infer.DeleteResponse{}, nil
}

// Diff marks all input fields as requiring replacement.
func (i *Snapshot) Diff(
	ctx context.Context, req infer.DiffRequest[SnapshotArgs, SnapshotState],
) (infer.DiffResponse, error) {

	olds := req.State
	news := req.Inputs.applyDefaults()

	diff := map[string]p.PropertyDiff{}
	replaceFields := map[string]bool{
		"instanceName": olds.InstanceName != news.InstanceName,
		"snapshotName": olds.SnapshotName != news.SnapshotName,
		"comment":      olds.Comment != news.Comment,
	}

	hasChanges := false
	for field, changed := range replaceFields {
		if changed {
			diff[field] = p.PropertyDiff{Kind: p.UpdateReplace}
			hasChanges = true
		}
	}

	// DeleteBeforeReplace: snapshot IDs are "<instance>.<snapshot>" — a snapshot
	// with the same name on the same instance cannot be created while the old one
	// exists. Pulumi's default create-before-delete order would fail or adopt the
	// old snapshot and then delete it as the "original".
	return p.DiffResponse{
		DeleteBeforeReplace: hasChanges,
		HasChanges:          hasChanges,
		DetailedDiff:        diff,
	}, nil
}
