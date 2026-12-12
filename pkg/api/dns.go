package api

// ClusterDomain is the operator's default for generated service hostnames.
type ClusterDomain struct {
	Name string
	// Reserved reports whether the domain is reserved in Uncloud DNS or set and managed externally.
	Reserved bool
}

// DNSRecord describes a wildcard address record. The provider fills in FQDN.
type DNSRecord struct {
	Name   string   `json:"name,omitempty"`
	Type   string   `json:"type,omitempty"`
	Values []string `json:"values,omitempty"`
	FQDN   string   `json:"fqdn,omitempty"`
}
