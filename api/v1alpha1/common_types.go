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

// Condition types shared by every kind in this API group.
const (
	// ConditionReady reports whether the resource can be used by its consumers:
	// the server answers, the database exists, the Secret holds a credential
	// that authenticates.
	ConditionReady = "Ready"
	// ConditionSynced reports whether the last reconciliation brought the
	// PostgreSQL state in line with the spec.
	ConditionSynced = "Synced"
)

// Condition reasons. They are part of the API: alerts and tests match on them.
const (
	ReasonInSync            = "InSync"
	ReasonAvailable         = "Available"
	ReasonServerNotFound    = "ServerNotFound"
	ReasonServerUnreachable = "ServerUnreachable"
	ReasonAdminSecretError  = "AdminSecretError"
	ReasonDatabaseNotReady  = "DatabaseNotReady"
	ReasonSchemaNotFound    = "SchemaNotFound"
	ReasonSecretConflict    = "SecretConflict"
	ReasonRoleNameConflict  = "RoleNameConflict"
	ReasonNameConflict      = "NameConflict"
	ReasonTLSError          = "TLSError"
	ReasonLoginRejected     = "LoginRejected"
	ReasonActiveConnections = "ActiveConnections"
	ReasonRoleOwnsObjects   = "RoleOwnsObjects"
	ReasonReconcileError    = "ReconcileError"
)

// Finalizer is set on Database and DatabaseRole so the operator can apply the
// deletion policy before the object disappears from the API.
const Finalizer = "pgtenant.dev/finalizer"

// AnnotationRotate forces a credential rotation on a DatabaseRole. Setting it
// to a non-empty value that differs from the last one honoured triggers
// exactly one rotation; removing it triggers none.
const AnnotationRotate = "pgtenant.dev/rotate"

// DeletionPolicy tells the operator what to do in PostgreSQL when the custom
// resource is deleted.
// +kubebuilder:validation:Enum=Retain;Drop
type DeletionPolicy string

const (
	// DeletionPolicyRetain leaves the PostgreSQL object in place.
	DeletionPolicyRetain DeletionPolicy = "Retain"
	// DeletionPolicyDrop removes the PostgreSQL object, provided nothing is
	// still using it.
	DeletionPolicyDrop DeletionPolicy = "Drop"
)

// LocalReference names another object in the same namespace.
type LocalReference struct {
	// name of the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}
