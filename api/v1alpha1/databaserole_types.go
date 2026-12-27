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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DatabasePrivilege is a privilege on the database itself, granted on top of
// CONNECT (which every DatabaseRole receives).
// +kubebuilder:validation:Enum=CREATE;TEMPORARY
type DatabasePrivilege string

// SchemaPrivilege is a privilege on a schema.
// +kubebuilder:validation:Enum=USAGE;CREATE
type SchemaPrivilege string

// SchemaGrant lists the privileges the role holds on one schema.
type SchemaGrant struct {
	// name of the schema. It must already exist in the database.
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]{0,62}$`
	// +required
	Name string `json:"name"`

	// privileges on the schema.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	// +required
	Privileges []SchemaPrivilege `json:"privileges"`
}

// Grants is the full set of privileges granted to the group role. Any other
// privilege granted to it on the database, or on a schema it does not own, is
// revoked.
type Grants struct {
	// database privileges granted in addition to CONNECT.
	// +listType=set
	// +optional
	Database []DatabasePrivilege `json:"database,omitempty"`

	// schemas the role may use.
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	// +optional
	Schemas []SchemaGrant `json:"schemas,omitempty"`
}

// Rotation configures scheduled credential rotation.
// +kubebuilder:validation:XValidation:rule="!has(self.gracePeriod) || duration(self.gracePeriod) < duration(self.interval)",message="gracePeriod must be shorter than interval"
type Rotation struct {
	// interval between two rotations.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m')",message="interval must be at least 1m"
	// +required
	Interval metav1.Duration `json:"interval"`

	// gracePeriod is how long the previous credential keeps working after a
	// rotation, so that clients have time to pick up the new Secret.
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="gracePeriod cannot be negative"
	// +optional
	GracePeriod *metav1.Duration `json:"gracePeriod,omitempty"`
}

// DatabaseRoleSpec is the desired state of a tenant role.
type DatabaseRoleSpec struct {
	// serverRef names the PostgresServer, in the same namespace. Immutable.
	// +required
	ServerRef LocalReference `json:"serverRef"`

	// databaseRef names the Database object, in the same namespace, the role
	// is granted access to. Immutable.
	// +required
	DatabaseRef LocalReference `json:"databaseRef"`

	// roleName is the name of the PostgreSQL group role that carries the
	// grants. Two login roles, <roleName>_a and <roleName>_b, are members of
	// it and take turns being the active credential. Immutable.
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]{0,60}$`
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('pg_')",message="names starting with pg_ are reserved by PostgreSQL"
	// +kubebuilder:validation:XValidation:rule="!(self in ['public', 'none'])",message="public and none are reserved by PostgreSQL"
	// +required
	RoleName string `json:"roleName"`

	// grants held by the role.
	// +optional
	Grants Grants `json:"grants,omitzero"`

	// rotation schedule. Without it the credential is rotated only on demand
	// (annotation pgtenant.dev/rotate).
	// +optional
	Rotation *Rotation `json:"rotation,omitempty"`

	// secretName is the name of the Secret that receives the credential.
	// Defaults to the name of this object. Immutable.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// deletionPolicy decides what happens to the PostgreSQL roles when this
	// object is deleted. Retain keeps them; Drop removes them once they have
	// no active session and own no object.
	// +kubebuilder:default=Retain
	// +optional
	DeletionPolicy DeletionPolicy `json:"deletionPolicy,omitempty"`
}

// DatabaseRoleStatus is the observed state of a DatabaseRole. It never
// contains secret material.
type DatabaseRoleStatus struct {
	// observedGeneration is the generation of the spec the conditions refer to.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// syncedGeneration is the last generation of the spec that was fully
	// applied to PostgreSQL. Once it equals metadata.generation, a difference
	// found in PostgreSQL was not caused by the spec: it is drift. Unlike the
	// Synced condition it survives a failed pass, so drift that appears
	// during an outage is still counted when the server is back.
	// +optional
	SyncedGeneration int64 `json:"syncedGeneration,omitempty"`

	// secretName is the Secret holding the active credential.
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// activeUsername is the login role currently published in the Secret.
	// +optional
	ActiveUsername string `json:"activeUsername,omitempty"`

	// lastRotationTime is when the active credential was issued.
	// +optional
	LastRotationTime *metav1.Time `json:"lastRotationTime,omitempty"`

	// nextRotationTime is when the next scheduled rotation is due.
	// +optional
	NextRotationTime *metav1.Time `json:"nextRotationTime,omitempty"`

	// conditions: Ready (the Secret holds a credential that authenticates)
	// and Synced (the last reconciliation matched the spec).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=pgrole
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.roleName`
// +kubebuilder:printcolumn:name="Database",type=string,JSONPath=`.spec.databaseRef.name`
// +kubebuilder:printcolumn:name="Active",type=string,JSONPath=`.status.activeUsername`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Synced")].reason`,priority=1
// +kubebuilder:printcolumn:name="Last-Rotation",type=date,JSONPath=`.status.lastRotationTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// DatabaseRole is a tenant role on a managed Database, with its credential
// published in a Secret and rotated without downtime.
type DatabaseRole struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec DatabaseRoleSpec `json:"spec"`

	// +optional
	Status DatabaseRoleStatus `json:"status,omitzero"`
}

// CredentialsSecretName returns the name of the Secret that receives the
// credential.
func (r *DatabaseRole) CredentialsSecretName() string {
	if r.Spec.SecretName != "" {
		return r.Spec.SecretName
	}
	return r.Name
}

// +kubebuilder:object:root=true

// DatabaseRoleList contains a list of DatabaseRole.
type DatabaseRoleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DatabaseRole `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &DatabaseRole{}, &DatabaseRoleList{})
		return nil
	})
}
