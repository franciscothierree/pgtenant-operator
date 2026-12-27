/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package v1alpha1

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

// SetupDatabaseRoleWebhookWithManager registers the webhook for DatabaseRole in the manager.
func SetupDatabaseRoleWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &pgtenantv1alpha1.DatabaseRole{}).
		WithValidator(&DatabaseRoleValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-pgtenant-dev-v1alpha1-databaserole,mutating=false,failurePolicy=fail,sideEffects=None,groups=pgtenant.dev,resources=databaseroles,verbs=update,versions=v1alpha1,name=vdatabaserole-v1alpha1.kb.io,admissionReviewVersions=v1

// DatabaseRoleValidator rejects updates that would make a DatabaseRole point
// at other PostgreSQL roles or another Secret: the ones it created would be
// orphaned with their privileges.
type DatabaseRoleValidator struct{}

// ValidateCreate accepts everything: creation rules live in the CRD schema.
func (v *DatabaseRoleValidator) ValidateCreate(context.Context, *pgtenantv1alpha1.DatabaseRole) (admission.Warnings, error) {
	return nil, nil
}

// ValidateUpdate rejects changes to immutable fields.
func (v *DatabaseRoleValidator) ValidateUpdate(
	_ context.Context, oldObj, newObj *pgtenantv1alpha1.DatabaseRole,
) (admission.Warnings, error) {
	spec := field.NewPath("spec")
	var errs field.ErrorList
	errs = appendIfChanged(errs, spec.Child("roleName"), oldObj.Spec.RoleName, newObj.Spec.RoleName)
	errs = appendIfChanged(errs, spec.Child("serverRef", "name"), oldObj.Spec.ServerRef.Name, newObj.Spec.ServerRef.Name)
	errs = appendIfChanged(errs, spec.Child("databaseRef", "name"),
		oldObj.Spec.DatabaseRef.Name, newObj.Spec.DatabaseRef.Name)
	errs = appendIfChanged(errs, spec.Child("secretName"),
		oldObj.CredentialsSecretName(), newObj.CredentialsSecretName())
	if len(errs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(
		pgtenantv1alpha1.SchemeGroupVersion.WithKind("DatabaseRole").GroupKind(), newObj.Name, errs)
}

// ValidateDelete accepts everything.
func (v *DatabaseRoleValidator) ValidateDelete(context.Context, *pgtenantv1alpha1.DatabaseRole) (admission.Warnings, error) {
	return nil, nil
}
