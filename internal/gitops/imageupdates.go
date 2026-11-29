// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The states of a pending image update (gitops-rigger-design.md 5.11).
const (
	ImageProposed = "proposed"
	ImageApplying = "applying"
	ImageFailed   = "failed"
)

// imageUpdatesItem is the item of the Variable that holds the entries.
const imageUpdatesItem = "entries"

// imageHealthWait bounds the wait for the deployments of an applied image;
// tests shorten it.
var imageHealthWait = 5 * time.Minute

// ImageUpdate is the marker of a pending image update: written by the
// updater (a separate tool) when it opens a pull request and when the pull
// request is merged, cleared by the controller once the image runs, kept
// as failed when the run of it failed. It holds no desired state.
type ImageUpdate struct {
	// Image is the repository of the image (registry.example/acme/api, or
	// api), From and To its tags.
	Image       string    `json:"image"`
	From        string    `json:"from"`
	To          string    `json:"to"`
	PullRequest string    `json:"pull_request,omitempty"`
	Proposed    time.Time `json:"proposed,omitzero"`
	State       string    `json:"state"`
	Failures    int       `json:"failures,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
}

// String is an entry for a log: "api: 1.4.2 -> 1.4.3".
func (u *ImageUpdate) String() string { return u.Image + ": " + u.From + " -> " + u.To }

// imageUpdatesPath is the Variable of a binding's pending image updates.
func imageUpdatesPath(binding string) string { return "gitops/" + binding + "/image-updates" }

// LoadImageUpdates reads the pending image updates of a binding; none is
// an empty list.
func LoadImageUpdates(ctx context.Context, client APIClient, b *config.GitOpsBinding) ([]ImageUpdate, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodGet, "/v1/var/"+imageUpdatesPath(b.Name)+"?"+storeQuery(b), nil)
	switch {
	case err != nil:
		return nil, fmt.Errorf("reading the image updates of the binding %s: %w", b.Name, err)
	case status == http.StatusNotFound:
		return nil, nil
	case status != http.StatusOK:
		return nil, fmt.Errorf("reading the image updates of the binding %s: %w", b.Name, &apiError{Status: status, Body: body})
	}

	var variable struct{ Items map[string]string }
	if err := json.Unmarshal([]byte(body), &variable); err != nil {
		return nil, fmt.Errorf("reading the image updates of the binding %s: %w", b.Name, err)
	}
	var out []ImageUpdate
	if raw := variable.Items[imageUpdatesItem]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, fmt.Errorf("the image updates of the binding %s are not readable: %w", b.Name, err)
		}
	}
	return out, nil
}

// SaveImageUpdates writes the pending image updates of a binding; none
// deletes the Variable.
func SaveImageUpdates(ctx context.Context, client APIClient, b *config.GitOpsBinding, entries []ImageUpdate) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	path := "/v1/var/" + imageUpdatesPath(b.Name) + "?" + storeQuery(b)
	if len(entries) == 0 {
		status, body, err := client.API(ctx, http.MethodDelete, path, nil)
		if err != nil {
			return fmt.Errorf("deleting the image updates of the binding %s: %w", b.Name, err)
		}
		if status != http.StatusOK && status != http.StatusNotFound {
			return fmt.Errorf("deleting the image updates of the binding %s: %w", b.Name, &apiError{Status: status, Body: body})
		}
		return nil
	}

	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"Namespace": namespaceOf(b), "Path": imageUpdatesPath(b.Name), "Items": map[string]string{imageUpdatesItem: string(raw)},
	})
	if err != nil {
		return err
	}
	status, answer, err := client.API(ctx, http.MethodPut, path, body)
	if err != nil {
		return fmt.Errorf("writing the image updates of the binding %s: %w", b.Name, err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("writing the image updates of the binding %s: %w", b.Name, &apiError{Status: status, Body: answer})
	}
	return nil
}

// runningImage is an image a task of a job of the binding runs.
type runningImage struct {
	Job        string
	Namespace  string
	Repository string
	Tag        string
}

// jobImages are the images the jobs of the releases of a binding run.
func jobImages(ctx context.Context, client APIClient, b *config.GitOpsBinding, st *BindingStatus) ([]runningImage, error) {
	owned, err := OwnedReleases(ctx, client, b, st)
	if err != nil {
		return nil, err
	}

	var out []runningImage
	for _, rel := range owned {
		q := url.Values{"namespace": {rel.Namespace}}
		if b.Region != "" {
			q.Set("region", b.Region)
		}
		var r struct {
			Status struct {
				Resources []struct {
					Type string `json:"type"`
					Name string `json:"name"`
					Hook string `json:"hook"`
				} `json:"resources"`
			}
		}
		if err := getAPI(ctx, client, "/v1/release/"+url.PathEscape(rel.Release)+"?"+q.Encode(), &r); err != nil {
			return nil, fmt.Errorf("the release %s/%s: %w", rel.Namespace, rel.Release, err)
		}
		for _, res := range r.Status.Resources {
			if res.Type != "job" || res.Hook != "" {
				continue
			}
			var job struct {
				TaskGroups []struct {
					Tasks []struct {
						Config map[string]any
					}
				}
			}
			if err := getAPI(ctx, client, "/v1/job/"+url.PathEscape(res.Name)+"?"+q.Encode(), &job); err != nil {
				return nil, fmt.Errorf("the job %s/%s: %w", rel.Namespace, res.Name, err)
			}
			for _, tg := range job.TaskGroups {
				for _, t := range tg.Tasks {
					image, _ := t.Config["image"].(string)
					if image == "" {
						continue
					}
					repo, tag := splitImage(image)
					out = append(out, runningImage{Job: res.Name, Namespace: rel.Namespace, Repository: repo, Tag: tag})
				}
			}
		}
	}
	return out, nil
}

// splitImage splits an image reference into its repository and tag; a
// digest is the tag.
func splitImage(ref string) (string, string) {
	if repo, digest, ok := strings.Cut(ref, "@"); ok {
		return repo, digest
	}
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// imageMatches reports whether a running repository is the image of an
// entry: the same, or ending in /<image>.
func imageMatches(running, image string) bool {
	return running == image || strings.HasSuffix(running, "/"+image)
}

// deploymentHealth waits for the latest deployment of a job: nil once it
// succeeded (or the job has none), an error when it failed or did not end
// within the wait.
func deploymentHealth(ctx context.Context, client APIClient, b *config.GitOpsBinding, job, namespace string) error {
	q := url.Values{"namespace": {namespace}}
	if b.Region != "" {
		q.Set("region", b.Region)
	}
	deadline := time.Now().Add(imageHealthWait)
	for {
		var d *struct {
			Status            string
			StatusDescription string
		}
		if err := getAPI(ctx, client, "/v1/job/"+url.PathEscape(job)+"/deployment?"+q.Encode(), &d); err != nil {
			return fmt.Errorf("the deployment of the job %s: %w", job, err)
		}
		switch {
		case d == nil || d.Status == "successful":
			return nil
		case d.Status == "failed" || d.Status == "cancelled":
			return fmt.Errorf("the deployment of the job %s %s: %s", job, d.Status, d.StatusDescription)
		case time.Now().After(deadline):
			return fmt.Errorf("the deployment of the job %s is still %s after %s", job, d.Status, imageHealthWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(imageHealthWait / 30):
		}
	}
}

// settleImageUpdates looks at the pending image updates of a binding after
// a run (5.11). After a run that applied, an applying entry whose image
// runs at its new tag in a healthy deployment is cleared; one whose
// deployment failed is marked failed; one whose image does not run yet
// stays. After a failed run every applying entry is marked failed. It
// returns the entries it cleared and those it marked failed.
func settleImageUpdates(ctx context.Context, client APIClient, b *config.GitOpsBinding, st *BindingStatus, runErr error) (cleared, failed []ImageUpdate, err error) {
	entries, err := LoadImageUpdates(ctx, client, b)
	if err != nil || !slices.ContainsFunc(entries, func(u ImageUpdate) bool { return u.State == ImageApplying }) {
		return nil, nil, err
	}

	fail := func(u *ImageUpdate, why string) {
		u.State, u.Failures, u.LastError = ImageFailed, u.Failures+1, clip(why, maxMessageBytes)
		failed = append(failed, *u)
	}

	var images []runningImage
	if runErr == nil {
		if images, err = jobImages(ctx, client, b, st); err != nil {
			return nil, nil, err
		}
	}

	kept := make([]ImageUpdate, 0, len(entries))
	for _, u := range entries {
		if u.State != ImageApplying {
			kept = append(kept, u)
			continue
		}
		if runErr != nil {
			fail(&u, runErr.Error())
			kept = append(kept, u)
			continue
		}

		i := slices.IndexFunc(images, func(r runningImage) bool { return imageMatches(r.Repository, u.Image) && r.Tag == u.To })
		if i < 0 {
			kept = append(kept, u) // the merged commit is not applied yet
			continue
		}
		if herr := deploymentHealth(ctx, client, b, images[i].Job, images[i].Namespace); herr != nil {
			if errors.Is(herr, context.Canceled) {
				return nil, nil, herr
			}
			fail(&u, herr.Error())
			kept = append(kept, u)
			continue
		}
		cleared = append(cleared, u)
	}

	if len(cleared) == 0 && len(failed) == 0 {
		return nil, nil, nil
	}
	return cleared, failed, SaveImageUpdates(ctx, client, b, kept)
}
