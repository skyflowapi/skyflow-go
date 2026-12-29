package client

import (
	"fmt"
	"slices"
	"sync"

	"github.com/skyflowapi/skyflow-go/v2/internal/validation"
	"github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	vaultutils "github.com/skyflowapi/skyflow-go/v2/utils/common"
	error "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
	logs "github.com/skyflowapi/skyflow-go/v2/utils/messages"
)

type Skyflow struct {
	vaultServices      map[string]*vaultService
	connectionServices map[string]*connectionService
	detectServices     map[string]*detectService
	credentials        *vaultutils.Credentials
	logLevel           logger.LogLevel
	customHeaders      map[vaultutils.CustomHeaderKey]string
	httpConfig         vaultutils.HttpConfig
	// mu guards the maps and client-level settings above, so a client can be shared by
	// goroutines that call vaults while others add, update or remove configs.
	mu sync.RWMutex
	// updateMu makes updates reach the controllers in the order they changed the client.
	// An update changes the client under mu, then releases mu before it passes the change to
	// the controllers: a controller can be busy with a token request for up to a call's
	// timeout, and other goroutines must still be able to use the client meanwhile.
	updateMu sync.Mutex
}

type Option func(*Skyflow) *error.SkyflowError

// NewSkyflow initializes a Skyflow client with the given options.
func NewSkyflow(opts ...Option) (*Skyflow, *error.SkyflowError) {
	client := &Skyflow{
		vaultServices:      make(map[string]*vaultService),
		connectionServices: make(map[string]*connectionService),
		detectServices:     make(map[string]*detectService),
		credentials:        nil,
	}

	for _, opt := range opts {
		if err := opt(client); err != nil {
			return nil, err
		}
	}

	logger.Info(logs.CLIENT_INITIALIZED)
	return client, nil
}

// WithVaults sets a vault configuration.
func WithVaults(config ...vaultutils.VaultConfig) Option {
	return func(s *Skyflow) *error.SkyflowError {
		if config == nil {
			logger.Error(logs.EMPTY_VAULT_ARRAY)
			return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.EMPTY_VAULT_CONFIG))
		} else if len(config) == 0 {
			logger.Error(logs.EMPTY_VAULT_ARRAY)
			return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.EMPTY_VAULT_CONFIG))
		}

		for _, vaultConfig := range config {
			if err := s.vaultIdExists(vaultConfig.VaultId); err != nil {
				return err
			}
			// validate the config
			logger.Info(logs.VALIDATING_VAULT_CONFIG)
			if err := validation.ValidateVaultConfig(vaultConfig); err != nil {
				return err
			}

			// create vault service for config
			s.vaultServices[vaultConfig.VaultId] = &vaultService{
				config:   &vaultConfig,
				logLevel: &s.logLevel,
			}

			s.detectServices[vaultConfig.VaultId] = newDetectService(vaultConfig, s.detectSettings(), &s.logLevel)
		}
		return nil
	}
}

// WithConnections sets a connection configuration.
func WithConnections(config ...vaultutils.ConnectionConfig) Option {
	return func(s *Skyflow) *error.SkyflowError {

		if config == nil {
			logger.Error(logs.EMPTY_CONNECTION_ARRAY)
			return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.EMPTY_CONNECTION_CONFIG))
		} else if len(config) == 0 {
			logger.Error(logs.EMPTY_CONNECTION_ARRAY)
			return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.EMPTY_CONNECTION_CONFIG))
		}

		for _, connectionConfig := range config {
			if _, exists := s.connectionServices[connectionConfig.ConnectionId]; exists {
				logger.Error(fmt.Sprintf(logs.CONNECTION_CONFIG_EXISTS, connectionConfig.ConnectionId))
				return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.CONNECTION_ID_EXISTS_IN_CONFIG_LIST, connectionConfig.ConnectionId))
			}
			// validate the config
			logger.Info(logs.VALIDATING_CONNECTION_CONFIG)
			if err := validation.ValidateConnectionConfig(connectionConfig); err != nil {
				return err
			}

			// create the connection service
			s.connectionServices[connectionConfig.ConnectionId] = &connectionService{
				config:   &connectionConfig,
				logLevel: &s.logLevel,
			}
		}
		return nil
	}
}

// WithCredentials sets credentials for the Skyflow client.
func WithCredentials(credentials vaultutils.Credentials) Option {
	return func(s *Skyflow) *error.SkyflowError {
		logger.Info(logs.VALIDATING_CRED)
		if err := validation.ValidateCredentials(credentials); err != nil {
			return err
		}
		s.credentials = &credentials
		s.syncDetect()
		return nil
	}
}

// WithLogLevel sets the logging level.
// The level is process-wide: it is shared by every client of the v2 and flowvault SDKs.
func WithLogLevel(logLevel logger.LogLevel) Option {
	return func(s *Skyflow) *error.SkyflowError {
		s.logLevel = logLevel
		logger.SetLogLevel(logLevel)
		return nil
	}
}

// WithHttpConfig sets client-level timeouts for vault, Detect and connection calls. Returns
// an error if a timeout is negative. See HttpConfig for what each one bounds.
func WithHttpConfig(httpConfig vaultutils.HttpConfig) Option {
	return func(s *Skyflow) *error.SkyflowError {
		if err := validation.ValidateHttpConfig(httpConfig); err != nil {
			return err
		}
		s.httpConfig = httpConfig
		s.syncDetect()
		return nil
	}
}

// WithCustomHeaders sets custom headers sent with every request from this client.
func WithCustomHeaders(headers map[vaultutils.CustomHeaderKey]string) Option {
	return func(s *Skyflow) *error.SkyflowError {
		s.customHeaders = headers
		s.syncDetect()
		return nil
	}
}

// Vault retrieves a vault service by ID.
func (s *Skyflow) Vault(vaultID ...string) (*vaultService, *error.SkyflowError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// get vaultapi config if available in vaultapi configs, skyflow or env
	config, err := getVaultConfig(s.vaultServices, vaultID...)
	if err != nil {
		return nil, err
	}
	vaultService := s.vaultServices[config.VaultId]
	// The service keeps one controller for its life, so every call made through the service
	// shares its lock and config, and updates reach it in place. Each call of Vault starts
	// with a fresh token, as when it built a new controller. The controller gets its own copy
	// of the config: it changes its copy under its own lock, and the client its copy under mu.
	if vaultService.controller == nil {
		controllerConfig := *config
		vaultService.controller = &controller.VaultController{
			Config:        &controllerConfig,
			Loglevel:      &s.logLevel,
			CommonCreds:   s.credentials,
			CustomHeaders: s.customHeaders,
			HttpConfig:    s.httpConfig,
		}
	} else {
		vaultService.controller.ResetToken()
	}
	return vaultService, nil
}

func (s *Skyflow) Connection(connectionId ...string) (*connectionService, *error.SkyflowError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, err := getConnectionConfig(s.connectionServices, connectionId...)
	if err != nil {
		return nil, err
	}
	connectionService := s.connectionServices[config.ConnectionId]
	// The service keeps one controller for its life, with its own copy of the config, and
	// each call of Connection starts with a fresh token, as in Vault.
	if connectionService.controller == nil {
		controllerConfig := *config
		connectionService.controller = &controller.ConnectionController{
			Config:      &controllerConfig,
			Loglevel:    &s.logLevel,
			CommonCreds: s.credentials,
			HttpConfig:  s.httpConfig,
		}
	} else {
		connectionService.controller.ResetToken()
	}
	return connectionService, nil
}

// Detect returns the Detect service of a vault: the vault with vaultID, or the first
// configured vault when none is given. Its methods call the Detect APIs.
func (s *Skyflow) Detect(vaultID ...string) (*detectService, *error.SkyflowError) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	config, err := getDetectConfig(s.detectServices, vaultID...)
	if err != nil {
		return nil, err
	}
	// getDetectConfig returns the config of a registered service, so the lookup always hits.
	return s.detectServices[config.VaultId], nil
}

// GetVaultConfig returns a copy of the VaultConfig registered under vaultId, or an error
// if it is not found. Changing the copy doesn't change the client: use UpdateVaultConfig.
// See copyContext for which Credentials.Context values are copied.
func (s *Skyflow) GetVaultConfig(vaultId string) (*vaultutils.VaultConfig, *error.SkyflowError) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	config, exist := s.vaultServices[vaultId]
	if !exist {
		return nil, error.NewSkyflowError(error.INVALID_INPUT_CODE, error.VAULT_ID_NOT_IN_CONFIG_LIST)
	}
	copied := *config.config
	copied.Credentials = copyCredentials(copied.Credentials)
	return &copied, nil
}

// GetConnectionConfig returns a copy of the ConnectionConfig registered under connId, or an
// error if it is not found. Changing the copy doesn't change the client: use UpdateConnectionConfig.
// See copyContext for which Credentials.Context values are copied.
func (s *Skyflow) GetConnectionConfig(connId string) (*vaultutils.ConnectionConfig, *error.SkyflowError) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	config, exist := s.connectionServices[connId]
	if !exist {
		return nil, error.NewSkyflowError(error.INVALID_INPUT_CODE, error.CONNECTION_ID_NOT_IN_CONFIG_LIST)
	}
	copied := *config.config
	copied.Credentials = copyCredentials(copied.Credentials)
	return &copied, nil
}

// GetSkyflowCredentials returns a copy of the client-level credentials, or nil if none are
// set. Changing the copy doesn't change the client: use UpdateSkyflowCredentials. See
// copyContext for which Credentials.Context values are copied.
func (s *Skyflow) GetSkyflowCredentials() *vaultutils.Credentials {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.credentials == nil {
		return nil
	}
	copied := copyCredentials(*s.credentials)
	return &copied
}

// UpdateLogLevel changes the log level for the client.
// The level is process-wide: it is shared by every client of the v2 and flowvault SDKs.
func (s *Skyflow) UpdateLogLevel(logLevel logger.LogLevel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logLevel = logLevel
	for _, service := range s.vaultServices {
		service.logLevel = &s.logLevel
	}
	for _, service := range s.connectionServices {
		service.logLevel = &s.logLevel
	}
	for _, service := range s.detectServices {
		service.logLevel = &s.logLevel
	}
	logger.SetLogLevel(logLevel)
	logger.Info(fmt.Sprintf(logs.CURRENT_LOG_LEVEL, logLevel))
}

// UpdateSkyflowCredentials sets or replaces the client-level credentials and passes them to
// every vault and connection in use. Returns an error if the credentials are invalid.
func (s *Skyflow) UpdateSkyflowCredentials(credentials vaultutils.Credentials) *error.SkyflowError {
	return s.setCredentials(credentials)
}

// setCredentials validates credentials, stores them as the client-level credentials and
// passes them to the controllers, after releasing mu.
func (s *Skyflow) setCredentials(credentials vaultutils.Credentials) *error.SkyflowError {
	if err := validation.ValidateCredentials(credentials); err != nil {
		return err
	}
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	vaults, connections := s.storeCredentials(&credentials)
	for _, vaultController := range vaults {
		vaultController.SetCommonCredentials(&credentials)
	}
	for _, connectionController := range connections {
		connectionController.SetCommonCredentials(&credentials)
	}
	return nil
}

// storeCredentials sets the client-level credentials under mu, for Detect too, and returns
// the vault and connection controllers to pass them to.
func (s *Skyflow) storeCredentials(credentials *vaultutils.Credentials) ([]*controller.VaultController, []*controller.ConnectionController) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credentials = credentials
	s.syncDetect()
	var vaults []*controller.VaultController
	for _, service := range s.vaultServices {
		if service.controller != nil {
			vaults = append(vaults, service.controller)
		}
	}
	var connections []*controller.ConnectionController
	for _, service := range s.connectionServices {
		if service.controller != nil {
			connections = append(connections, service.controller)
		}
	}
	return vaults, connections
}

// UpdateVaultConfig updates the credentials, cluster ID, or environment of an existing vault config.
// Returns an error if vaultId is empty or the config is not registered.
func (s *Skyflow) UpdateVaultConfig(updatedConfig vaultutils.VaultConfig) *error.SkyflowError {
	logger.Info(logs.VALIDATING_VAULT_CONFIG)
	if err := validation.ValidateUpdateVaultConfig(updatedConfig); err != nil {
		return err
	}
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	vaultController, err := s.storeVaultConfigUpdate(updatedConfig)
	if err != nil {
		return err
	}
	// The controller merges the update into its own copy under its own lock, by the same
	// rules as mergeVaultConfig, so a call in flight never sees a half-applied update.
	if vaultController != nil {
		vaultController.ApplyConfigUpdate(updatedConfig)
	}
	return nil
}

// storeVaultConfigUpdate merges an update into the client's configs of the vault, its Detect
// one included, under mu. It returns the vault's controller, if it has one, to pass the update to.
func (s *Skyflow) storeVaultConfigUpdate(updatedConfig vaultutils.VaultConfig) (*controller.VaultController, *error.SkyflowError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vaultSvc, vaultExists := s.vaultServices[updatedConfig.VaultId]
	detectSvc, detectExists := s.detectServices[updatedConfig.VaultId]
	if !vaultExists && !detectExists {
		logger.Error(fmt.Sprintf(logs.VAULT_CONFIG_DOES_NOT_EXIST, updatedConfig.VaultId))
		return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
	}
	var vaultController *controller.VaultController
	if vaultExists {
		vaultSvc.config = mergeVaultConfig(updatedConfig, vaultSvc.config)
		vaultController = vaultSvc.controller
	}
	if detectExists {
		s.updateDetect(detectSvc, updatedConfig)
		detectSvc.config = mergeVaultConfig(updatedConfig, detectSvc.config)
	}
	return vaultController, nil
}

// mergeVaultConfig returns updated, with the credentials, cluster ID and base vault URL of
// current wherever updated leaves them unset. Env is always taken from updated. The stored
// URL is kept only when updated sets neither a URL nor a cluster ID: a URL takes precedence
// over a cluster ID, so keeping it would make an update to another cluster have no effect.
func mergeVaultConfig(updated vaultutils.VaultConfig, current *vaultutils.VaultConfig) *vaultutils.VaultConfig {
	if current != nil {
		if isCredentialsEmpty(updated.Credentials) {
			updated.Credentials = current.Credentials
		}
		if updated.BaseVaultUrl == "" && updated.BaseVaultURL == "" && updated.ClusterId == "" {
			updated.BaseVaultUrl = current.BaseVaultUrl
			updated.BaseVaultURL = current.BaseVaultURL
		}
		if updated.ClusterId == "" {
			updated.ClusterId = current.ClusterId
		}
	}
	return &updated
}

// UpdateConnectionConfig updates the credentials or URL of an existing connection config.
// Returns an error if connectionId is empty or the config is not registered.
func (s *Skyflow) UpdateConnectionConfig(updatedConfig vaultutils.ConnectionConfig) *error.SkyflowError {
	logger.Info(logs.VALIDATING_CONNECTION_CONFIG)
	if err := validation.ValidateUpdateConnectionConfig(updatedConfig); err != nil {
		return err
	}
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	connectionController, err := s.storeConnectionConfigUpdate(updatedConfig)
	if err != nil {
		return err
	}
	// As in UpdateVaultConfig: the controller merges the update into its own copy.
	if connectionController != nil {
		connectionController.ApplyConfigUpdate(updatedConfig)
	}
	return nil
}

// storeConnectionConfigUpdate merges an update into the client's config of the connection
// under mu. It returns the connection's controller, if it has one, to pass the update to.
func (s *Skyflow) storeConnectionConfigUpdate(updatedConfig vaultutils.ConnectionConfig) (*controller.ConnectionController, *error.SkyflowError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	connSvc, exists := s.connectionServices[updatedConfig.ConnectionId]
	if !exists {
		logger.Error(fmt.Sprintf(logs.CONNECTION_CONFIG_DOES_NOT_EXIST, updatedConfig.ConnectionId))
		return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.CONNECTION_ID_NOT_IN_CONFIG_LIST)
	}
	connSvc.config = mergeConnectionConfig(updatedConfig, connSvc.config)
	return connSvc.controller, nil
}

// mergeConnectionConfig returns a copy of current with the credentials and URL of updated
// wherever updated sets them, by the same rules as ConnectionController.ApplyConfigUpdate.
func mergeConnectionConfig(updated vaultutils.ConnectionConfig, current *vaultutils.ConnectionConfig) *vaultutils.ConnectionConfig {
	merged := *current
	if !isCredentialsEmpty(updated.Credentials) {
		merged.Credentials = updated.Credentials
	}
	if updated.ConnectionUrl != "" {
		merged.ConnectionUrl = updated.ConnectionUrl
	}
	return &merged
}

// GetLoglevel returns the level last set on this client. Another client, in either SDK,
// may have changed the process-wide level since.
func (s *Skyflow) GetLoglevel() *logger.LogLevel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	loglevel := s.logLevel
	return &loglevel
}

func (s *Skyflow) vaultIdExists(vaultId string) *error.SkyflowError {
	if _, exists := s.vaultServices[vaultId]; exists {
		logger.Error(fmt.Sprintf(logs.VAULT_CONFIG_EXISTS, vaultId))
		return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.VAULT_ID_EXISTS_IN_CONFIG_LIST, vaultId))
	}
	if _, exists := s.detectServices[vaultId]; exists {
		logger.Error(fmt.Sprintf(logs.VAULT_CONFIG_EXISTS, vaultId))
		return error.NewSkyflowError(error.INVALID_INPUT_CODE, fmt.Sprintf(error.VAULT_ID_EXISTS_IN_CONFIG_LIST, vaultId))
	}
	return nil
}

// AddVaultConfig registers a new vault config with the client.
// Returns an error if the config is invalid or the vault ID is already registered.
func (s *Skyflow) AddVaultConfig(config vaultutils.VaultConfig) *error.SkyflowError {
	s.mu.Lock()
	defer s.mu.Unlock()
	logger.Info(logs.VALIDATING_VAULT_CONFIG)
	if err := validation.ValidateVaultConfig(config); err != nil {
		return err
	}
	if err := s.vaultIdExists(config.VaultId); err != nil {
		return err
	}

	s.vaultServices[config.VaultId] = &vaultService{
		config:   &config,
		logLevel: &s.logLevel,
	}
	s.detectServices[config.VaultId] = newDetectService(config, s.detectSettings(), &s.logLevel)
	logger.Info(fmt.Sprintf(logs.VAULT_CONTROLLER_INITIALIZED, config.VaultId))
	return nil
}

// AddSkyflowCredentials sets or replaces client-level credentials and propagates them to all active controllers.
func (s *Skyflow) AddSkyflowCredentials(config vaultutils.Credentials) *error.SkyflowError {
	return s.setCredentials(config)
}

// AddConnectionConfig registers a new connection config with the client.
// Returns an error if the config is invalid or the connection ID is already registered.
func (s *Skyflow) AddConnectionConfig(config vaultutils.ConnectionConfig) *error.SkyflowError {
	s.mu.Lock()
	defer s.mu.Unlock()
	logger.Info(logs.VALIDATING_CONNECTION_CONFIG)
	if err := validation.ValidateConnectionConfig(config); err != nil {
		return err
	}
	if _, exists := s.connectionServices[config.ConnectionId]; exists {
		logger.Error(fmt.Sprintf(logs.CONNECTION_CONFIG_EXISTS, config.ConnectionId))
		return error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.CONNECTION_ID_EXISTS_IN_CONFIG_LIST)
	}
	s.connectionServices[config.ConnectionId] = &connectionService{
		config:   &config,
		logLevel: &s.logLevel,
	}
	logger.Info(fmt.Sprintf(logs.CONNECTION_CONTROLLER_INITIALIZED, config.ConnectionId))
	return nil
}

// RemoveVaultConfig removes the vault config registered under vaultId.
// Returns an error if the vault ID is not registered in any service.
func (s *Skyflow) RemoveVaultConfig(vaultId string) *error.SkyflowError {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, inVault := s.vaultServices[vaultId]
	_, inDetect := s.detectServices[vaultId]
	if !inVault && !inDetect {
		logger.Error(fmt.Sprintf(logs.VAULT_ID_CONFIG_DOES_NOT_EXIST, vaultId))
		return error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
	}
	if inVault {
		delete(s.vaultServices, vaultId)
	}
	if inDetect {
		delete(s.detectServices, vaultId)
	}
	return nil
}

// RemoveConnectionConfig removes the connection config registered under connectionId.
// Returns an error if the connection ID is not registered.
func (s *Skyflow) RemoveConnectionConfig(connectionId string) *error.SkyflowError {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.connectionServices[connectionId]; !exists {
		logger.Error(fmt.Sprintf(logs.CONNECTION_CONFIG_DOES_NOT_EXIST, connectionId))
		return error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.CONNECTION_ID_NOT_IN_CONFIG_LIST)
	}
	delete(s.connectionServices, connectionId)
	return nil
}

// Deprecated: Use GetVaultConfig instead.
func (s *Skyflow) GetVault(vaultId string) (*vaultutils.VaultConfig, *error.SkyflowError) {
	logger.Warn(logs.DEPRECATED_METHOD_GET_VAULT)
	return s.GetVaultConfig(vaultId)
}

// Deprecated: Use GetConnectionConfig instead.
func (s *Skyflow) GetConnection(connId string) (*vaultutils.ConnectionConfig, *error.SkyflowError) {
	logger.Warn(logs.DEPRECATED_METHOD_GET_CONNECTION)
	return s.GetConnectionConfig(connId)
}

// Deprecated: Use AddVaultConfig instead.
func (s *Skyflow) AddVault(config vaultutils.VaultConfig) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_ADD_VAULT)
	return s.AddVaultConfig(config)
}

// Deprecated: Use AddConnectionConfig instead.
func (s *Skyflow) AddConnection(config vaultutils.ConnectionConfig) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_ADD_CONNECTION)
	return s.AddConnectionConfig(config)
}

// Deprecated: Use UpdateVaultConfig instead.
func (s *Skyflow) UpdateVault(updatedConfig vaultutils.VaultConfig) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_UPDATE_VAULT)
	return s.UpdateVaultConfig(updatedConfig)
}

// Deprecated: Use UpdateConnectionConfig instead.
func (s *Skyflow) UpdateConnection(updatedConfig vaultutils.ConnectionConfig) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_UPDATE_CONNECTION)
	return s.UpdateConnectionConfig(updatedConfig)
}

// Deprecated: Use RemoveVaultConfig instead.
func (s *Skyflow) RemoveVault(vaultId string) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_REMOVE_VAULT)
	return s.RemoveVaultConfig(vaultId)
}

// Deprecated: Use RemoveConnectionConfig instead.
func (s *Skyflow) RemoveConnection(connectionId string) *error.SkyflowError {
	logger.Warn(logs.DEPRECATED_METHOD_REMOVE_CONNECTION)
	return s.RemoveConnectionConfig(connectionId)
}

// vault utils or helper func
func getVaultConfig(builder map[string]*vaultService, vaultID ...string) (*vaultutils.VaultConfig, *error.SkyflowError) {
	// if vaultapi configs are empty
	if len(builder) == 0 {
		return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.EMPTY_VAULT_CONFIG)
	}

	// if vaultapi is passed
	if len(vaultID) > 0 && len(builder) > 0 {
		config, exists := builder[vaultID[0]]
		if !exists {
			return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
		}
		return config.config, nil
	}

	// No vaultapi ID passed, return the first vaultapi config available
	for _, cfg := range builder {
		return cfg.config, nil
	}

	return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
}
func getDetectConfig(builder map[string]*detectService, vaultID ...string) (*vaultutils.VaultConfig, *error.SkyflowError) {
	// if vaultapi configs are empty
	if len(builder) == 0 {
		return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.EMPTY_VAULT_CONFIG)
	}

	// if vaultapi is passed
	if len(vaultID) > 0 && len(builder) > 0 {
		config, exists := builder[vaultID[0]]
		if !exists {
			return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
		}
		return config.config, nil
	}

	// No vaultapi ID passed, return the first vaultapi config available
	for _, cfg := range builder {
		return cfg.config, nil
	}

	return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.VAULT_ID_NOT_IN_CONFIG_LIST)
}
func isCredentialsEmpty(creds vaultutils.Credentials) bool {
	return creds.Path == "" &&
		creds.CredentialsString == "" &&
		creds.Token == "" && creds.ApiKey == ""
}
func getConnectionConfig(builder map[string]*connectionService, connectionId ...string) (*vaultutils.ConnectionConfig, *error.SkyflowError) {
	// if connection configs are empty
	if len(builder) == 0 {
		return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.EMPTY_CONNECTION_CONFIG)
	}

	// if connection id is passed
	if len(connectionId) > 0 && len(builder) > 0 {
		config, exists := builder[connectionId[0]]
		if !exists {
			return nil, error.NewSkyflowError(error.ErrorCodesEnum(error.INVALID_INPUT_CODE), error.CONNECTION_ID_NOT_IN_CONFIG_LIST)
		}
		return config.config, nil
	}

	// No conenction ID passed, return the first config available
	for _, cfg := range builder {
		return cfg.config, nil
	}

	return nil, nil
}

// copyCredentials gives credentials their own Roles slice and Context value, so a caller
// changing a returned config's credentials doesn't change the client.
func copyCredentials(credentials vaultutils.Credentials) vaultutils.Credentials {
	credentials.Roles = slices.Clone(credentials.Roles)
	credentials.Context = copyContext(credentials.Context)
	return credentials
}

// maxContextDepth is how deep copyContext copies a credentials context. Deeper values are
// shared with the client, so a context that contains itself can't recurse without end.
const maxContextDepth = 32

// copyContext copies a credentials context: map[string]interface{} and []interface{} values
// are copied, nested up to maxContextDepth levels. Every other value is returned as it is:
// strings, numbers and booleans can't be changed, and other maps, slices and pointers, such
// as a map[string]string, stay shared with the client.
func copyContext(value interface{}) interface{} {
	return copyContextAt(value, 0)
}

func copyContextAt(value interface{}, depth int) interface{} {
	if depth >= maxContextDepth {
		return value
	}
	switch typed := value.(type) {
	case map[string]interface{}:
		// A nil map stays a nil map of the same type, not an empty one.
		if typed == nil {
			return typed
		}
		copied := make(map[string]interface{}, len(typed))
		for key, item := range typed {
			copied[key] = copyContextAt(item, depth+1)
		}
		return copied
	case []interface{}:
		// A nil slice stays a nil slice of the same type, not an empty one.
		if typed == nil {
			return typed
		}
		copied := make([]interface{}, len(typed))
		for index, item := range typed {
			copied[index] = copyContextAt(item, depth+1)
		}
		return copied
	default:
		return value
	}
}
