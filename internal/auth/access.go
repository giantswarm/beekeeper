package auth

import (
	"context"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/beekeeper/internal/config"
)

// AccessReviewer says whether a person may use an organization's namespace:
// whether they are a member, and so may register runners and be a host.
type AccessReviewer interface {
	// Review returns whether the person may, and why not.
	Review(ctx context.Context, person Caller, namespace string) (allowed bool, reason string, err error)
}

// SubjectAccessReviewer asks the Kubernetes API with a SubjectAccessReview.
type SubjectAccessReviewer struct {
	client client.Client
	attrs  config.HostAccess
}

// NewSubjectAccessReviewer reviews access with the configured resource
// attributes.
func NewSubjectAccessReviewer(c client.Client, attrs config.HostAccess) *SubjectAccessReviewer {
	return &SubjectAccessReviewer{client: c, attrs: attrs}
}

// Review implements AccessReviewer.
func (s *SubjectAccessReviewer) Review(ctx context.Context, person Caller, namespace string) (bool, string, error) {
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   person.Username,
		Groups: person.Groups,
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: namespace,
			Group:     s.attrs.Group,
			Resource:  s.attrs.Resource,
			Verb:      s.attrs.Verb,
		},
	}}
	if err := s.client.Create(ctx, sar); err != nil {
		return false, "", fmt.Errorf("review access of %s to %s: %w", person.Username, namespace, err)
	}
	if sar.Status.Allowed && !sar.Status.Denied {
		return true, "", nil
	}
	if !sar.Status.Denied && sar.Status.EvaluationError != "" {
		return false, "", fmt.Errorf("review access of %s to %s: %s", person.Username, namespace, sar.Status.EvaluationError)
	}
	reason := fmt.Sprintf("%s may not %s %s.%s in %s", person.Username, s.attrs.Verb, s.attrs.Resource, s.attrs.Group, namespace)
	if sar.Status.Reason != "" {
		reason += ": " + sar.Status.Reason
	}
	return false, reason, nil
}
