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

// SecretCredentialsReference points at a Secret holding a PostgreSQL username
// and password.
type SecretCredentialsReference struct {
	// name of the Secret, in the namespace of the PostgresServer.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// usernameKey is the key of the Secret that holds the username.
	// +kubebuilder:default=username
	// +optional
	UsernameKey string `json:"usernameKey,omitempty"`

	// passwordKey is the key of the Secret that holds the password.
	// +kubebuilder:default=password
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
}

// PostgresServerSpec describes how to reach an existing PostgreSQL server.
// The operator never creates or configures the server itself.
type PostgresServerSpec struct {
	// host is the DNS name or IP address of the server.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Host string `json:"host"`

	// port the server listens on.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=5432
	// +optional
	Port int32 `json:"port,omitempty"`

	// sslMode is passed to the PostgreSQL driver for operator connections.
	// +kubebuilder:validation:Enum=disable;require;verify-ca;verify-full
	// +kubebuilder:default=require
	// +optional
	SSLMode string `json:"sslMode,omitempty"`

	// maintenanceDatabase is the database the operator connects to for
	// server-wide statements (CREATE DATABASE, CREATE ROLE).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default=postgres
	// +optional
	MaintenanceDatabase string `json:"maintenanceDatabase,omitempty"`

	// adminSecretRef references the credentials of a role allowed to create
	// databases and roles.
	// +required
	AdminSecretRef SecretCredentialsReference `json:"adminSecretRef"`
}

// PostgresServerStatus is the observed state of a PostgresServer.
type PostgresServerStatus struct {
	// observedGeneration is the generation of the spec the conditions refer to.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// version is the server_version reported by PostgreSQL at the last
	// successful connection.
	// +optional
	Version string `json:"version,omitempty"`

	// conditions: Ready is True while the operator can connect and authenticate.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=pgserver
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.spec.host`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PostgresServer is a connection reference to a PostgreSQL server that already
// exists. Database and DatabaseRole objects point at it.
type PostgresServer struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec PostgresServerSpec `json:"spec"`

	// +optional
	Status PostgresServerStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PostgresServerList contains a list of PostgresServer.
type PostgresServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []PostgresServer `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &PostgresServer{}, &PostgresServerList{})
		return nil
	})
}
