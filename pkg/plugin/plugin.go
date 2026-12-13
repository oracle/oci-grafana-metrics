// Copyright © 2023 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.
package plugin

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/pkg/errors"

	"github.com/dgraph-io/ristretto"
	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/backend/resource/httpadapter"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/common/auth"
	"github.com/oracle/oci-go-sdk/v65/identity"
	"github.com/oracle/oci-go-sdk/v65/monitoring"

	"github.com/oracle/oci-grafana-metrics/pkg/plugin/constants"
	"github.com/oracle/oci-grafana-metrics/pkg/plugin/models"
)

const MaxPagesToFetch = 20
const SingleTenancyKey = "DEFAULT/"
const NoTenancy = "NoTenancy"

var EmptyString string = ""
var EmptyKeyPass *string = &EmptyString

type TenancyAccess struct {
	monitoringClient monitoring.MonitoringClient
	identityClient   identity.IdentityClient
	config           common.ConfigurationProvider
	regionClients    map[string]*monitoring.MonitoringClient
	mu               sync.RWMutex
	customDomain     string // Sovereign cloud domain for endpoint fallback if SDK region discovery fails
}

// GetMonitoringClientForRegion returns a monitoring client configured for the specified region.
// Clients are lazily created and cached. Empty region or ALL_REGION returns the default client.
// SECURITY: The region parameter is validated before use to prevent SSRF attacks.
//
// Canonicalization (TrimSpace + ToLower) happens once here so that the cache key,
// validator input, and SetRegion() argument all see the same form. Resource handlers
// already canonicalize at the HTTP boundary; this is the single source of truth for
// callers reaching the SDK directly.
func (ta *TenancyAccess) GetMonitoringClientForRegion(region string) (*monitoring.MonitoringClient, error) {
	region = strings.ToLower(strings.TrimSpace(region))
	if region == "" || region == constants.ALL_REGION {
		return &ta.monitoringClient, nil
	}

	if err := ValidateRegion(region); err != nil {
		return nil, fmt.Errorf("GetMonitoringClientForRegion: rejected invalid region: %w", err)
	}

	ta.mu.RLock()
	client, ok := ta.regionClients[region]
	ta.mu.RUnlock()

	if ok {
		return client, nil
	}

	ta.mu.Lock()
	defer ta.mu.Unlock()

	// Double-check after acquiring write lock
	if client, ok := ta.regionClients[region]; ok {
		return client, nil
	}

	newClient, err := monitoring.NewMonitoringClientWithConfigurationProvider(ta.config)
	if err != nil {
		return nil, fmt.Errorf("error creating monitoring client for region %s: %w", region, err)
	}

	rp := clientRetryPolicy()
	newClient.Configuration.RetryPolicy = &rp
	newClient.SetRegion(region)

	// Safety net: if SDK region discovery failed at startup, SetRegion may resolve
	// sovereign cloud regions to the wrong domain (oraclecloud.com). Verify and
	// fall back to manual endpoint construction using the configured custom domain.
	if ta.customDomain != "" && !strings.Contains(newClient.Host, ta.customDomain) {
		// SECURITY: Validate custom domain before constructing endpoint URL
		if err := ValidateCustomDomain(ta.customDomain); err != nil {
			return nil, fmt.Errorf("GetMonitoringClientForRegion: invalid custom domain: %w", err)
		}
		fallbackHost := "https://telemetry." + region + "." + ta.customDomain
		// Operational signal: SDK region resolution missed and we are constructing the
		// endpoint manually. The host itself is operator-configured non-secret data, but
		// we omit it from the log to keep the message stable for alerting.
		backend.Logger.Warn("SDK region resolution missed; using custom domain fallback",
			"method", "GetMonitoringClientForRegion",
			"region", region)
		newClient.Host = fallbackHost
	}

	ta.regionClients[region] = &newClient
	return &newClient, nil
}

type OCIDatasource struct {
	tenancyAccess map[string]*TenancyAccess
	logger        log.Logger
	nameToOCID    map[string]string
	// timeCacheUpdated time.Time
	backend.CallResourceHandler
	// clients  *client.OCIClients
	settings *models.OCIDatasourceSettings
	cache    *ristretto.Cache
}

type OCIConfigFile struct {
	tenancyocid  map[string]string
	region       map[string]string
	user         map[string]string
	fingerprint  map[string]string
	privkey      map[string]string
	privkeypass  map[string]*string
	customregion map[string]string
	customdomain map[string]string
	logger       log.Logger
}

type OCISecuredSettings struct {
	Profile_0      string `json:"profile0,omitempty"`
	Tenancy_0      string `json:"tenancy0,omitempty"`
	Region_0       string `json:"region0,omitempty"`
	User_0         string `json:"user0,omitempty"`
	Privkey_0      string `json:"privkey0,omitempty"`
	Fingerprint_0  string `json:"fingerprint0,omitempty"`
	CustomRegion_0 string `json:"customregion0,omitempty"`
	CustomDomain_0 string `json:"customdomain0,omitempty"`

	Profile_1      string `json:"profile1,omitempty"`
	Tenancy_1      string `json:"tenancy1,omitempty"`
	Region_1       string `json:"region1,omitempty"`
	User_1         string `json:"user1,omitempty"`
	Fingerprint_1  string `json:"fingerprint1,omitempty"`
	Privkey_1      string `json:"privkey1,omitempty"`
	CustomRegion_1 string `json:"customregion1,omitempty"`
	CustomDomain_1 string `json:"customdomain1,omitempty"`

	Profile_2      string `json:"profile2,omitempty"`
	Tenancy_2      string `json:"tenancy2,omitempty"`
	Region_2       string `json:"region2,omitempty"`
	User_2         string `json:"user2,omitempty"`
	Fingerprint_2  string `json:"fingerprint2,omitempty"`
	Privkey_2      string `json:"privkey2,omitempty"`
	CustomRegion_2 string `json:"customregion2,omitempty"`
	CustomDomain_2 string `json:"customdomain2,omitempty"`

	Profile_3      string `json:"profile3,omitempty"`
	Tenancy_3      string `json:"tenancy3,omitempty"`
	Region_3       string `json:"region3,omitempty"`
	User_3         string `json:"user3,omitempty"`
	Fingerprint_3  string `json:"fingerprint3,omitempty"`
	Privkey_3      string `json:"privkey3,omitempty"`
	CustomRegion_3 string `json:"customregion3,omitempty"`
	CustomDomain_3 string `json:"customdomain3,omitempty"`

	Profile_4      string `json:"profile4,omitempty"`
	Tenancy_4      string `json:"tenancy4,omitempty"`
	Region_4       string `json:"region4,omitempty"`
	User_4         string `json:"user4,omitempty"`
	Fingerprint_4  string `json:"fingerprint4,omitempty"`
	Privkey_4      string `json:"privkey4,omitempty"`
	CustomRegion_4 string `json:"customregion4,omitempty"`
	CustomDomain_4 string `json:"customdomain4,omitempty"`

	Profile_5      string `json:"profile5,omitempty"`
	Tenancy_5      string `json:"tenancy5,omitempty"`
	Region_5       string `json:"region5,omitempty"`
	User_5         string `json:"user5,omitempty"`
	Fingerprint_5  string `json:"fingerprint5,omitempty"`
	Privkey_5      string `json:"privkey5,omitempty"`
	CustomRegion_5 string `json:"customregion5,omitempty"`
	CustomDomain_5 string `json:"customdomain5,omitempty"`

	Xtenancy_0 string `json:"xtenancy0,omitempty"`
}

// NewOCIConfigFile - constructor
func NewOCIConfigFile() *OCIConfigFile {
	return &OCIConfigFile{
		tenancyocid:  make(map[string]string),
		region:       make(map[string]string),
		user:         make(map[string]string),
		fingerprint:  make(map[string]string),
		privkey:      make(map[string]string),
		privkeypass:  make(map[string]*string),
		customregion: make(map[string]string),
		customdomain: make(map[string]string),
		logger:       log.DefaultLogger,
	}
}

// NewOCIDatasourceConstructor - constructor
func NewOCIDatasourceConstructor() *OCIDatasource {
	return &OCIDatasource{
		tenancyAccess: make(map[string]*TenancyAccess),
		logger:        log.DefaultLogger,
		nameToOCID:    make(map[string]string),
	}
}

// NewOCIDatasource creates a new instance of OCIDatasource with the provided settings.
// It initializes the datasource settings, config provider, and cache, and registers HTTP routes.
//
// Parameters:
//   - settings: backend.DataSourceInstanceSettings containing the datasource instance settings.
//
// Returns:
//   - instancemgmt.Instance: The created OCIDatasource instance.
//   - error: An error if the datasource creation fails.
func NewOCIDatasource(settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	backend.Logger.Debug("NewOCIDatasource", "instanceID", settings.ID)

	o := NewOCIDatasourceConstructor()
	dsSettings := &models.OCIDatasourceSettings{}

	if err := dsSettings.Load(settings); err != nil {
		backend.Logger.Error("failed to load datasource settings", "method", "NewOCIDatasource", "error", err)
		return nil, err
	}
	o.settings = dsSettings

	backend.Logger.Debug("datasource settings loaded", "environment", dsSettings.Environment, "tenancyMode", dsSettings.TenancyMode)

	if len(o.tenancyAccess) == 0 {
		err := o.getConfigProvider(dsSettings.Environment, dsSettings.TenancyMode, settings)
		if err != nil {
			return nil, err
		}
	}

	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e7,     // number of keys to track frequency of (10M).
		MaxCost:     1 << 30, // maximum cost of cache (1GB).
		BufferItems: 64,      // number of keys per Get buffer.
		Metrics:     false,
	})
	if err != nil {
		backend.Logger.Error("failed to create cache", "method", "NewOCIDatasource", "error", err)
		return nil, err
	}
	o.cache = cache

	mux := http.NewServeMux()
	o.registerRoutes(mux)
	o.CallResourceHandler = httpadapter.New(mux)

	return o, nil
}

/**
* @Description: QueryData handles the execution of multiple queries against the OCI Monitoring service.
* It iterates through each query in the request, executes it, and aggregates the results into a single response.
*
* @param ctx context.Context - The context for the request.
* @param req *backend.QueryDataRequest - The request containing multiple queries to be executed.
*
* @return *backend.QueryDataResponse - The response containing the results of all executed queries.
* @return error - An error if any of the queries fail or if there are issues processing the request.
*
* @Details:
*   - This function is the main entry point for handling data queries in the OCI Grafana plugin.
*   - It receives a `QueryDataRequest` which can contain multiple individual queries.
*   - For each query, it calls the `query` method to execute the query and get the result.
*   - The results are then stored in a `QueryDataResponse` using the query's `RefID` as the key.
*   - The function logs the start of the query process and returns the aggregated response.
*   - If any error occurs during the query execution, it will be returned.
 */
func (o *OCIDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	backend.Logger.Debug("QueryData", "datasource", req.PluginContext.DataSourceInstanceSettings.Name)

	// create response struct
	response := backend.NewQueryDataResponse()

	// loop over queries and execute them individually.
	for _, q := range req.Queries {
		res := o.query(ctx, req.PluginContext, q)

		// saving the response in a hashmap based on with RefID as identifier
		response.Responses[q.RefID] = res
	}

	return response, nil
}

// CheckHealth Handles health checks sent from Grafana to the plugin.
// The main use case for these health checks is the test button on the
// datasource configuration page which allows users to verify that
// a datasource is working as expected.
func (o *OCIDatasource) CheckHealth(ctx context.Context, req *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	backend.Logger.Debug("CheckHealth", "pluginID", req.PluginContext.PluginID)

	hRes := &backend.CheckHealthResult{}

	if err := o.TestConnectivity(ctx); err != nil {
		hRes.Status = backend.HealthStatusError
		hRes.Message = err.Error()
		backend.Logger.Error("health check failed", "method", "CheckHealth", "error", err)
		return hRes, nil
	}

	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusOk,
		Message: "Success",
	}, nil
}

// OCILoadSettings loads and processes OCI configuration settings from the Grafana data source instance settings.
//
// This function handles both secured and non-secured settings, combining them to create a comprehensive
// configuration. Non-sensitive fields (profile names, regions, custom region identifiers) are read from
// plaintext JSONData. Sensitive credentials (private keys, tenancy OCIDs, user OCIDs, fingerprints,
// custom domains) are read exclusively from DecryptedSecureJSONData to prevent credential exposure.
//
// Parameters:
//   - req: backend.DataSourceInstanceSettings - The data source instance settings from Grafana.
//
// Returns:
//   - *OCIConfigFile: A pointer to an OCIConfigFile struct containing the parsed settings.
//   - error: An error if any issues occur during the loading or parsing of settings.
func OCILoadSettings(req backend.DataSourceInstanceSettings) (*OCIConfigFile, error) {
	q := NewOCIConfigFile()

	// Load non-sensitive settings from plaintext JSONData (profile names, regions, custom region identifiers)
	var nonsecdat models.OCIDatasourceSettings
	if err := json.Unmarshal(req.JSONData, &nonsecdat); err != nil {
		return nil, fmt.Errorf("can not read settings: %s", err.Error())
	}

	// SECURITY: Load sensitive credentials from DecryptedSecureJSONData (encrypted storage).
	// For backward compatibility with legacy deployments that may have credentials in plaintext
	// JSONData, we fall back to reading from JSONData if DecryptedSecureJSONData is empty,
	// but log a security warning so administrators can migrate to secureJsonData.
	var dat OCISecuredSettings
	decryptedJSONData := req.DecryptedSecureJSONData
	if len(decryptedJSONData) > 0 {
		transcode(decryptedJSONData, &dat)
	} else {
		// DEPRECATED: This plaintext-fallback branch exists so data sources provisioned before
		// the credential-encryption fix continue to work after upgrade. It is targeted for
		// removal in v6.0; operators should re-save each data source in Grafana to migrate
		// credentials into secureJsonData and clear the warning emitted below.
		if err := json.Unmarshal(req.JSONData, &dat); err != nil {
			return nil, fmt.Errorf("can not read secured settings: %s", err.Error())
		}
		backend.Logger.Warn("credentials loaded from plaintext jsonData",
			"method", "OCILoadSettings",
			"action", "resave_datasource_to_migrate")
	}

	// Merge non-sensitive fields from plaintext settings
	dat.Profile_0 = nonsecdat.Profile_0
	dat.Profile_1 = nonsecdat.Profile_1
	dat.Profile_2 = nonsecdat.Profile_2
	dat.Profile_3 = nonsecdat.Profile_3
	dat.Profile_4 = nonsecdat.Profile_4
	dat.Profile_5 = nonsecdat.Profile_5

	dat.Region_0 = nonsecdat.Region_0
	dat.Region_1 = nonsecdat.Region_1
	dat.Region_2 = nonsecdat.Region_2
	dat.Region_3 = nonsecdat.Region_3
	dat.Region_4 = nonsecdat.Region_4
	dat.Region_5 = nonsecdat.Region_5

	dat.Xtenancy_0 = nonsecdat.Xtenancy_0

	dat.CustomRegion_0 = nonsecdat.CustomRegion_0
	dat.CustomRegion_1 = nonsecdat.CustomRegion_1
	dat.CustomRegion_2 = nonsecdat.CustomRegion_2
	dat.CustomRegion_3 = nonsecdat.CustomRegion_3
	dat.CustomRegion_4 = nonsecdat.CustomRegion_4
	dat.CustomRegion_5 = nonsecdat.CustomRegion_5

	// Iterate the six profile blocks in order, stopping at the first empty profile
	blocks := [6]struct {
		Profile, Tenancy, Region, User, Privkey, Fingerprint, CustomRegion, CustomDomain string
	}{
		{dat.Profile_0, dat.Tenancy_0, dat.Region_0, dat.User_0, dat.Privkey_0, dat.Fingerprint_0, dat.CustomRegion_0, dat.CustomDomain_0},
		{dat.Profile_1, dat.Tenancy_1, dat.Region_1, dat.User_1, dat.Privkey_1, dat.Fingerprint_1, dat.CustomRegion_1, dat.CustomDomain_1},
		{dat.Profile_2, dat.Tenancy_2, dat.Region_2, dat.User_2, dat.Privkey_2, dat.Fingerprint_2, dat.CustomRegion_2, dat.CustomDomain_2},
		{dat.Profile_3, dat.Tenancy_3, dat.Region_3, dat.User_3, dat.Privkey_3, dat.Fingerprint_3, dat.CustomRegion_3, dat.CustomDomain_3},
		{dat.Profile_4, dat.Tenancy_4, dat.Region_4, dat.User_4, dat.Privkey_4, dat.Fingerprint_4, dat.CustomRegion_4, dat.CustomDomain_4},
		{dat.Profile_5, dat.Tenancy_5, dat.Region_5, dat.User_5, dat.Privkey_5, dat.Fingerprint_5, dat.CustomRegion_5, dat.CustomDomain_5},
	}

	for _, b := range blocks {
		if b.Profile == "" {
			break
		}
		key := b.Profile
		q.tenancyocid[key] = b.Tenancy
		q.region[key] = b.Region
		q.user[key] = b.User
		q.privkey[key] = b.Privkey
		q.fingerprint[key] = b.Fingerprint
		q.privkeypass[key] = EmptyKeyPass
		q.customregion[key] = b.CustomRegion
		q.customdomain[key] = b.CustomDomain
	}

	return q, nil
}

// getConfigProvider configures the OCI Datasource based on the provided environment and tenancy mode.
// It supports three environments: "local", "OCI Instance" and "OCI Session".
//
// Parameters:
// - environment: A string indicating the environment type ("local", "OCI Instance" or "OCI Session").
// - tenancymode: A string indicating the tenancy mode ("singletenancy" or "multitenancy").
// - req: A backend.DataSourceInstanceSettings object containing the datasource instance settings.
//
// Returns:
// - error: An error object if any issues occur during configuration, otherwise nil.
//
// For "local" environment:
// - Configures using User Principals.
// - Loads settings from the provided datasource instance settings.
// - Validates the PEM key.
// - Creates OCI monitoring and identity clients with retry policies.
// - Overrides region and domain if a custom region is configured.
// - Stores the configured clients in the tenancyAccess map.
//
// For "OCI Instance" environment:
// - Configures using Instance Principal.
// - Optionally configures cross-tenancy instance principal if Xtenancy_0 is set.
// - Creates OCI monitoring and identity clients.
// - Stores the configured clients in the tenancyAccess map.
//
// For "OCI Session" environment:
// - Configures using the session token profile of an OCI config file.
// - Creates OCI monitoring and identity clients.
// - Stores the configured clients in the tenancyAccess map.
//
// Returns an error if the environment type is unknown or if any configuration steps fail.
func (o *OCIDatasource) getConfigProvider(environment string, tenancymode string, req backend.DataSourceInstanceSettings) error {

	switch environment {
	case "local":
		log.DefaultLogger.Debug("Configuring using User Principals")

		q, err := OCILoadSettings(req)
		if err != nil {
			return errors.New("Error Loading config settings")
		}
		for key := range q.tenancyocid {

			var configProvider common.ConfigurationProvider
			if tenancymode != "multitenancy" {
				if key != "DEFAULT" {
					backend.Logger.Debug("single tenancy mode, skipping additional profile", "profile", key)
					continue
				}
			}
			// test if PEM key is valid
			block, _ := pem.Decode([]byte(q.privkey[key]))
			if block == nil {
				return errors.New("Invalid Private Key in profile " + key)
			}
			// Override region in Configuration Provider in case a Custom region is configured
			if q.customregion[key] != "" {
				// SECURITY: Validate custom region identifier before use
				if err := ValidateRegion(q.customregion[key]); err != nil {
					return fmt.Errorf("invalid custom region for profile %s: %w", key, err)
				}
				backend.Logger.Debug("using custom region", "method", "getConfigProvider", "customRegion", q.customregion[key])
				configProvider = common.NewRawConfigurationProvider(q.tenancyocid[key], q.user[key], q.customregion[key], q.fingerprint[key], q.privkey[key], q.privkeypass[key])

				// Register custom home region in SDK's global region map so that
				// SetRegion() can resolve sovereign cloud endpoints correctly
				if q.customdomain[key] != "" {
					// SECURITY: Validate custom domain before use in endpoint construction
					if err := ValidateCustomDomain(q.customdomain[key]); err != nil {
						return fmt.Errorf("invalid custom domain for profile %s: %w", key, err)
					}
					regionSchema := map[string]string{
						"regionIdentifier":     q.customregion[key],
						"realmKey":             q.customregion[key],
						"realmDomainComponent": q.customdomain[key],
						"regionKey":            q.customregion[key],
					}
					common.AddRegionSchemaForPlc(regionSchema)
				}
			} else {
				// SECURITY: Validate standard region before use
				if q.region[key] != "" {
					if err := ValidateRegion(q.region[key]); err != nil {
						return fmt.Errorf("invalid region for profile %s: %w", key, err)
					}
				}
				configProvider = common.NewRawConfigurationProvider(q.tenancyocid[key], q.user[key], q.region[key], q.fingerprint[key], q.privkey[key], q.privkeypass[key])
			}

			// creating oci monitoring client
			mrp := clientRetryPolicy()
			monitoringClient, err := monitoring.NewMonitoringClientWithConfigurationProvider(configProvider)
			if err != nil {
				backend.Logger.Error("failed to create monitoring client", "method", "getConfigProvider", "profile", key, "error", err)
				return errors.New("error with client")
			}
			monitoringClient.Configuration.RetryPolicy = &mrp

			// creating oci identity client
			irp := clientRetryPolicy()
			identityClient, err := identity.NewIdentityClientWithConfigurationProvider(configProvider)
			if err != nil {
				return errors.New("Error creating identity client")
			}
			identityClient.Configuration.RetryPolicy = &irp

			tenancyocid, err := configProvider.TenancyOCID()
			if err != nil {
				return errors.New("error with TenancyOCID")
			}
			ta := &TenancyAccess{
				monitoringClient: monitoringClient,
				identityClient:   identityClient,
				config:           configProvider,
				regionClients:    make(map[string]*monitoring.MonitoringClient),
				customDomain:     q.customdomain[key],
			}
			if tenancymode == "multitenancy" {
				o.tenancyAccess[key+"/"+tenancyocid] = ta
			} else {
				o.tenancyAccess[SingleTenancyKey] = ta
			}

			// Discover and register all subscribed sovereign cloud regions so that
			// SetRegion() resolves correct endpoints for cross-region queries.
			// Note: AddRegionSchemaForPlc is idempotent (skips already-registered regions),
			// so we register unconditionally to avoid StringToRegion side effects (IMDS, disk I/O).
			if q.customregion[key] != "" && q.customdomain[key] != "" {
				listReq := identity.ListRegionSubscriptionsRequest{TenancyId: common.String(tenancyocid)}
				response, regErr := identityClient.ListRegionSubscriptions(context.Background(), listReq)
				if regErr != nil {
					backend.Logger.Warn("getConfigProvider", "RegionDiscovery", "Failed to discover subscribed regions: "+regErr.Error())
				} else {
					for _, item := range response.Items {
						if item.RegionName == nil || *item.RegionName == "" {
							continue
						}
						regionName := *item.RegionName
						// Register unconditionally — AddRegionSchemaForPlc is a no-op
						// for regions already in the SDK's global map
						schema := map[string]string{
							"regionIdentifier":     regionName,
							"realmKey":             regionName,
							"realmDomainComponent": q.customdomain[key],
							"regionKey":            regionName,
						}
						common.AddRegionSchemaForPlc(schema)
						backend.Logger.Warn("getConfigProvider", "RegionDiscovery", "Registered sovereign region: "+regionName)
					}
				}
			}
		}
		return nil

	case "OCI Instance":
		log.DefaultLogger.Debug("Configuring using Instance Principal")
		var configProvider common.ConfigurationProvider
		configProvider, err := auth.InstancePrincipalConfigurationProvider()
		if err != nil {
			return errors.New("error with instance principals")
		}
		if o.settings.Xtenancy_0 != "" {
			log.DefaultLogger.Debug("Configuring using Cross Tenancy Instance Principal")
			tocid, _ := configProvider.TenancyOCID()
			log.DefaultLogger.Debug("Source Tenancy OCID: " + tocid)
			log.DefaultLogger.Debug("Target Tenancy OCID: " + o.settings.Xtenancy_0)
		}
		monitoringClient, err := monitoring.NewMonitoringClientWithConfigurationProvider(configProvider)
		if err != nil {
			backend.Logger.Error("failed to create monitoring client", "method", "getConfigProvider", "profile", SingleTenancyKey, "error", err)
			return errors.New("error with client")
		}
		identityClient, err := identity.NewIdentityClientWithConfigurationProvider(configProvider)
		if err != nil {
			return errors.New("Error creating identity client")
		}
		o.tenancyAccess[SingleTenancyKey] = &TenancyAccess{
			monitoringClient: monitoringClient,
			identityClient:   identityClient,
			config:           configProvider,
			regionClients:    make(map[string]*monitoring.MonitoringClient),
		}
		return nil

	case "OCI Session":
		log.DefaultLogger.Debug("Configuring using a session token profile")
		configProvider, err := sessionTokenConfigProvider(o.settings.SessionConfigFile, o.settings.SessionProfile)
		if err != nil {
			backend.Logger.Error("failed to load session token profile", "method", "getConfigProvider", "error", err)
			return errors.New("error with session token profile")
		}
		monitoringClient, err := monitoring.NewMonitoringClientWithConfigurationProvider(configProvider)
		if err != nil {
			backend.Logger.Error("failed to create monitoring client", "method", "getConfigProvider", "profile", SingleTenancyKey, "error", err)
			return errors.New("error with client")
		}
		identityClient, err := identity.NewIdentityClientWithConfigurationProvider(configProvider)
		if err != nil {
			return errors.New("Error creating identity client")
		}
		o.tenancyAccess[SingleTenancyKey] = &TenancyAccess{
			monitoringClient: monitoringClient,
			identityClient:   identityClient,
			config:           configProvider,
			regionClients:    make(map[string]*monitoring.MonitoringClient),
		}
		return nil

	default:
		return errors.New("unknown environment type")
	}
}

// sessionTokenProfile signs with the session token profile in an OCI config
// file. The SDK's file provider caches the config file for the life of the
// process, so this one reads the config, key and token again for every
// request: whatever keeps the session fresh only has to replace the files.
type sessionTokenProfile struct {
	configFile string
	profile    string
}

func sessionTokenConfigProvider(configFile string, profile string) (common.ConfigurationProvider, error) {
	if configFile == "" {
		return nil, errors.New("the session config file is not set")
	}
	if profile == "" {
		profile = "DEFAULT"
	}
	p := sessionTokenProfile{configFile: configFile, profile: profile}
	if ok, err := common.IsConfigurationProviderValid(p); !ok {
		return nil, err
	}
	return p, nil
}

// value returns one key of the profile, read from the config file now.
func (p sessionTokenProfile) value(key string) (string, error) {
	data, err := os.ReadFile(p.configFile)
	if err != nil {
		return "", err
	}
	section := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && section == p.profile && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v), nil
		}
	}
	return "", fmt.Errorf("profile %s of %s has no %s", p.profile, p.configFile, key)
}

// file returns the content of the file a key of the profile names.
func (p sessionTokenProfile) file(key string) ([]byte, error) {
	path, err := p.value(key)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func (p sessionTokenProfile) KeyID() (string, error) {
	token, err := p.file("security_token_file")
	if err != nil {
		return "", err
	}
	return "ST$" + strings.TrimSpace(string(token)), nil
}

func (p sessionTokenProfile) PrivateRSAKey() (*rsa.PrivateKey, error) {
	key, err := p.file("key_file")
	if err != nil {
		return nil, err
	}
	return common.PrivateKeyFromBytes(key, nil)
}

func (p sessionTokenProfile) TenancyOCID() (string, error) {
	return p.value("tenancy")
}

func (p sessionTokenProfile) Region() (string, error) {
	return p.value("region")
}

// A session token names its own user and is signed for without a fingerprint.
func (p sessionTokenProfile) UserOCID() (string, error) {
	return "", nil
}

func (p sessionTokenProfile) KeyFingerprint() (string, error) {
	return "", nil
}

func (p sessionTokenProfile) AuthType() (common.AuthConfig, error) {
	return common.AuthConfig{AuthType: common.UnknownAuthenticationType}, nil
}

// Refreshable makes the SDK sign again and retry when a request gets a 401.
func (p sessionTokenProfile) Refreshable() bool {
	return true
}
