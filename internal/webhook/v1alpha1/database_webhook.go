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
// Package v1alpha1 holds the validating admission webhooks. They enforce the
// one rule a CRD schema cannot express clearly: fields that identify the
// PostgreSQL object cannot change once the object exists.
package v1alpha1

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

// SetupDatabaseWebhookWithManager registers the webhook for Database in the manager.
func SetupDatabaseWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &pgtenantv1alpha1.Database{}).
		WithValidator(&DatabaseValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-pgtenant-dev-v1alpha1-database,mutating=false,failurePolicy=fail,sideEffects=None,groups=pgtenant.dev,resources=databases,verbs=update,versions=v1alpha1,name=vdatabase-v1alpha1.kb.io,admissionReviewVersions=v1

// DatabaseValidator rejects updates that would point a Database at another
// PostgreSQL database: the operator would lose track of the one it created.
type DatabaseValidator struct{}

// ValidateCreate accepts everything: creation rules live in the CRD schema.
func (v *DatabaseValidator) ValidateCreate(context.Context, *pgtenantv1alpha1.Database) (admission.Warnings, error) {
	return nil, nil
}

// ValidateUpdate rejects changes to immutable fields.
func (v *DatabaseValidator) ValidateUpdate(
	_ context.Context, oldObj, newObj *pgtenantv1alpha1.Database,
) (admission.Warnings, error) {
	spec := field.NewPath("spec")
	var errs field.ErrorList
	errs = appendIfChanged(errs, spec.Child("name"), oldObj.Spec.Name, newObj.Spec.Name)
	errs = appendIfChanged(errs, spec.Child("serverRef", "name"), oldObj.Spec.ServerRef.Name, newObj.Spec.ServerRef.Name)
	if len(errs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(pgtenantv1alpha1.SchemeGroupVersion.WithKind("Database").GroupKind(), newObj.Name, errs)
}

// ValidateDelete accepts everything.
func (v *DatabaseValidator) ValidateDelete(context.Context, *pgtenantv1alpha1.Database) (admission.Warnings, error) {
	return nil, nil
}

func appendIfChanged(errs field.ErrorList, path *field.Path, oldValue, newValue string) field.ErrorList {
	if oldValue == newValue {
		return errs
	}
	return append(errs, field.Invalid(path, newValue,
		"field is immutable; delete the object and create a new one to change it"))
}
