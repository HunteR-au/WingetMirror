// Package rest defines the winget REST source API wire types
// (see microsoft/winget-cli-restsource documentation/WinGet-1.10.0.yaml).
package rest

// Information is the payload of GET /information.
type Information struct {
	SourceIdentifier        string   `json:"SourceIdentifier"`
	ServerSupportedVersions []string `json:"ServerSupportedVersions"`
}

type InformationResponse struct {
	Data Information `json:"Data"`
}

// SearchRequestMatch is a keyword + match type pair.
type SearchRequestMatch struct {
	KeyWord   string `json:"KeyWord"`
	MatchType string `json:"MatchType"`
}

// SearchRequestFilter targets one package match field.
type SearchRequestFilter struct {
	PackageMatchField string             `json:"PackageMatchField"`
	RequestMatch      SearchRequestMatch `json:"RequestMatch"`
}

// ManifestSearchRequest is the body of POST /manifestSearch.
type ManifestSearchRequest struct {
	MaximumResults    int                   `json:"MaximumResults"`
	FetchAllManifests bool                  `json:"FetchAllManifests"`
	Query             *SearchRequestMatch   `json:"Query"`
	Inclusions        []SearchRequestFilter `json:"Inclusions"`
	Filters           []SearchRequestFilter `json:"Filters"`
}

// SearchVersion is one version entry in a search result.
type SearchVersion struct {
	PackageVersion               string   `json:"PackageVersion"`
	Channel                      string   `json:"Channel,omitempty"`
	PackageFamilyNames           []string `json:"PackageFamilyNames,omitempty"`
	ProductCodes                 []string `json:"ProductCodes,omitempty"`
	AppsAndFeaturesEntryVersions []string `json:"AppsAndFeaturesEntryVersions,omitempty"`
	UpgradeCodes                 []string `json:"UpgradeCodes,omitempty"`
}

// SearchResult is one package in a search response.
type SearchResult struct {
	PackageIdentifier string          `json:"PackageIdentifier"`
	PackageName       string          `json:"PackageName"`
	Publisher         string          `json:"Publisher"`
	Versions          []SearchVersion `json:"Versions"`
}

type SearchResponse struct {
	Data []SearchResult `json:"Data"`
}

// ManifestResponse wraps GET /packageManifests/{id}. Data is built
// dynamically so unrecognized manifest fields pass straight through.
type ManifestResponse struct {
	Data map[string]any `json:"Data"`
}

type ErrorResponse struct {
	ErrorCode    int    `json:"ErrorCode"`
	ErrorMessage string `json:"ErrorMessage"`
}
