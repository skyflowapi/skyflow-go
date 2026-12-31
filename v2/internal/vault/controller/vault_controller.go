package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"sync/atomic"

	"github.com/skyflowapi/skyflow-go/common/vaultclient"
	constants "github.com/skyflowapi/skyflow-go/v2/internal/constants"
	vaultapis "github.com/skyflowapi/skyflow-go/v2/internal/generated"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/client"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/core"
	"github.com/skyflowapi/skyflow-go/v2/internal/generated/option"
	"github.com/skyflowapi/skyflow-go/v2/internal/helpers"
	"github.com/skyflowapi/skyflow-go/v2/internal/validation"
	"github.com/skyflowapi/skyflow-go/v2/serviceaccount"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
	logs "github.com/skyflowapi/skyflow-go/v2/utils/messages"
)

type VaultController struct {
	Config        *common.VaultConfig
	CommonCreds   *common.Credentials
	Loglevel      *logger.LogLevel
	Token         string
	ApiKey        string
	ApiClient     client.Client
	CustomHeaders map[common.CustomHeaderKey]string
	// mu guards the token, the credentials, the config and ApiClient: concurrent calls
	// share the controller, and the client updates it in place.
	mu authLock
	// tokenKey is the credentialsKey the cached token was generated from.
	tokenKey string
	// tokenStale is set by ResetToken, so the next call drops the cached token.
	tokenStale atomic.Bool
}

// prepare builds the API client for one call and returns that call's own copy, so
// concurrent calls never use each other's client, headers or token. It stops waiting for
// the lock or a bearer token when ctx ends.
func (v *VaultController) prepare(ctx context.Context, requestHeaders map[common.CustomHeaderKey]string) (client.Client, *skyflowError.SkyflowError) {
	// Copied because the client is built after a cancelled call returns, when the caller may
	// already be changing its headers.
	headers := maps.Clone(requestHeaders)
	return runLocked(ctx, &v.mu, func() (client.Client, *skyflowError.SkyflowError) {
		v.dropTokenIfStale()
		if err := CreateRequestClientFunc(v, headers); err != nil {
			return client.Client{}, err
		}
		return v.ApiClient, nil
	})
}

// ResetToken drops the cached bearer token, so the next call generates a new one from the
// current credentials. A 401 response calls it, so a rejected token isn't sent again.
// It doesn't wait for a call in progress: the token is dropped when the next call prepares.
func (v *VaultController) ResetToken() {
	v.tokenStale.Store(true)
}

// dropTokenIfStale drops the cached token if ResetToken was called since the last call.
// It must be called while holding mu.
func (v *VaultController) dropTokenIfStale() {
	if v.tokenStale.Swap(false) {
		v.Token = ""
		v.ApiKey = ""
	}
}

// SetCommonCredentials replaces the client-level credentials and drops the cached token,
// so the next call authenticates with them.
func (v *VaultController) SetCommonCredentials(credentials *common.Credentials) {
	v.mu.lock()
	defer v.mu.unlock()
	v.CommonCreds = credentials
	v.Token = ""
	v.ApiKey = ""
	v.mu.forgetFailure()
}

// ApplyConfigUpdate merges an update into the vault config. Only the fields set on
// updated change, except Env, which is always applied. New credentials drop the cached
// token. A URL set through either field replaces the stored one; a cluster ID without a
// URL clears it, because a stored URL would take precedence over the cluster ID.
func (v *VaultController) ApplyConfigUpdate(updated common.VaultConfig) {
	v.mu.lock()
	defer v.mu.unlock()
	if !isCredentialsEmpty(updated.Credentials) {
		v.Config.Credentials = updated.Credentials
		v.Token = ""
		v.ApiKey = ""
		v.mu.forgetFailure()
	}
	if updated.BaseVaultUrl != "" || updated.BaseVaultURL != "" { //nolint:staticcheck // the deprecated field is still honoured
		v.Config.BaseVaultUrl = updated.BaseVaultUrl
		v.Config.BaseVaultURL = updated.BaseVaultURL //nolint:staticcheck // the deprecated field is still honoured
	} else if updated.ClusterId != "" {
		v.Config.BaseVaultUrl = ""
		v.Config.BaseVaultURL = "" //nolint:staticcheck // the deprecated field is still honoured
	}
	if updated.ClusterId != "" {
		v.Config.ClusterId = updated.ClusterId
	}
	v.Config.Env = updated.Env
}

var CreateRequestClientFunc = CreateRequestClient

// GenerateToken generates a bearer token using the provided credentials.
func GenerateToken(credentials common.Credentials) (*string, *skyflowError.SkyflowError) {
	var bearerToken string
	var options = common.BearerTokenOptions{}
	if credentials.Roles != nil {
		options.RoleIds = credentials.Roles
	}
	if credentials.Context != nil {
		options.Ctx = credentials.Context
	}
	switch {
	case credentials.Token != "":
		bearerToken = credentials.Token
	case credentials.ApiKey != "":
		bearerToken = credentials.ApiKey
	case credentials.Path != "":
		token, err := serviceaccount.GenerateBearerToken(credentials.Path, options)
		if err != nil {
			return nil, err
		}
		bearerToken = token.AccessToken
	case credentials.CredentialsString != "":
		token, err := serviceaccount.GenerateBearerTokenFromCreds(credentials.CredentialsString, options)
		if err != nil {
			return nil, err
		}
		bearerToken = token.AccessToken

	default:
		return nil, skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, skyflowError.INVALID_CREDENTIALS)
	}
	return &bearerToken, nil
}

// credentialsKey identifies credentials by their contents, so a change made in place, such as
// to a Context map, is noticed.
func credentialsKey(credentials common.Credentials) string {
	raw, err := json.Marshal(credentials)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// tokenUsable reports whether a cached token was generated from the credentials with key and
// doesn't expire soon. An empty tokenKey means the token didn't come from GenerateToken.
func tokenUsable(token, tokenKey, key string) bool {
	return token != "" && (tokenKey == "" || tokenKey == key) &&
		!helpers.Auth().ExpiresWithin(token, helpers.TokenRefreshMargin)
}

// SetBearerTokenForVaultController checks and updates the token if necessary.
func SetBearerTokenForVaultController(v *VaultController) *skyflowError.SkyflowError {
	// Validate token or generate a new one if expired or not set.
	credToUse, err := setVaultCredentials(v.Config, v.CommonCreds)
	if err != nil {
		return err
	}
	credsKey := credentialsKey(*credToUse)
	if !tokenUsable(v.Token, v.tokenKey, credsKey) {
		logger.Info(logs.GENERATE_BEARER_TOKEN_TRIGGERED)
		token, err := GenerateToken(*credToUse)
		if err != nil {
			return err
		}
		v.Token = *token
		v.tokenKey = credsKey
	} else {
		logger.Info(logs.REUSE_BEARER_TOKEN)
	}
	return nil
}
func CreateRequestClient(v *VaultController, requestHeaders map[common.CustomHeaderKey]string) *skyflowError.SkyflowError {
	token := ""
	if v.Config.Credentials.ApiKey != "" {
		v.ApiKey = v.Config.Credentials.ApiKey
		logger.Info(logs.USING_API_KEY)
	} else if v.Config.Credentials.Token != "" {
		if serviceaccount.IsExpired(v.Config.Credentials.Token) {
			logger.Error(logs.BEARER_TOKEN_EXPIRED)
			return skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, skyflowError.TOKEN_EXPIRED)
		} else {
			logger.Info(logs.USING_BEARER_TOKEN)
			v.Token = v.Config.Credentials.Token
		}
	} else {
		err := SetBearerTokenForVaultController(v)
		if err != nil {
			return err
		}
	}
	if v.ApiKey != "" {
		token = v.ApiKey
	} else if v.Token != "" {
		token = v.Token
	}

	header := http.Header{}
	if v.CustomHeaders != nil {
		for key, value := range v.CustomHeaders {
			header.Set(string(key), value)
		}
	}
	if requestHeaders != nil {
		for key, value := range requestHeaders {
			header.Set(string(key), value)
		}
	}
	header.Set(constants.SDK_METRICS_HEADER_KEY, helpers.CreateJsonMetadata())

	var baseURL string
	baseVaultUrl := v.Config.BaseVaultUrl
	if v.Config.BaseVaultURL != "" {
		if baseVaultUrl != "" {
			logger.Warn(logs.DEPRECATED_FIELD_BASE_VAULT_URL)
		} else {
			logger.Warn(logs.DEPRECATED_FIELD_BASE_VAULT_URL)
			baseVaultUrl = v.Config.BaseVaultURL
		}
	}
	if baseVaultUrl != "" {
		baseURL = baseVaultUrl
	} else {
		baseURL = helpers.GetURLWithEnv(v.Config.Env, v.Config.ClusterId)
	}

	client := client.NewClient(option.WithBaseURL(baseURL),
		option.WithToken(token),
		option.WithMaxAttempts(1),
		option.WithHTTPHeader(header),
		option.WithHTTPClient(helpers.FinalResponseClient(helpers.UnauthorizedHook(http.DefaultClient, v.ResetToken))),
	)

	v.ApiClient = *client
	return nil
}
func setVaultCredentials(config *common.VaultConfig, builderCreds *common.Credentials) (*common.Credentials, *skyflowError.SkyflowError) {
	// here if credentials are empty in the vaultapi config
	creds := common.Credentials{}
	if config == nil || isCredentialsEmpty(config.Credentials) {
		// here if builder credentials are available
		if builderCreds != nil && !isCredentialsEmpty(*builderCreds) {
			creds = *builderCreds
		} else if envCreds := vaultclient.EnvCredentials(); envCreds != "" {
			// SKYFLOW_CREDENTIALS from the environment, else from ./.env.
			creds.CredentialsString = envCreds
		} else {
			return nil, skyflowError.NewSkyflowError(skyflowError.ErrorCodesEnum(skyflowError.INVALID_INPUT_CODE), skyflowError.EMPTY_CREDENTIALS)
		}
	} else {
		creds = config.Credentials
	}
	return &creds, nil
}

func isCredentialsEmpty(creds common.Credentials) bool {
	return creds.Path == "" &&
		creds.CredentialsString == "" &&
		creds.Token == "" && creds.ApiKey == ""
}

func (v *VaultController) callBulkInsertAPI(ctx context.Context, apiClient client.Client, body vaultapis.RecordServiceInsertRecordBody, table string) (*vaultapis.V1InsertRecordResponse, error) {
	bulkResp, err := apiClient.Records.WithRawResponse.RecordServiceInsertRecord(ctx, v.Config.VaultId, table, &body)
	if err != nil {
		return nil, err
	}
	insertRecordRes := &vaultapis.V1InsertRecordResponse{}
	if bulkResp.Body != nil {
		insertRecordRes = bulkResp.Body
	}
	return insertRecordRes, nil
}

func (v *VaultController) callBatchInsertAPI(ctx context.Context, apiClient client.Client, body vaultapis.RecordServiceBatchOperationBody) (*core.Response[*vaultapis.V1BatchOperationResponse], error) {
	batchResp, err := apiClient.Records.WithRawResponse.RecordServiceBatchOperation(ctx, v.Config.VaultId, &body)
	if err != nil {
		return nil, err
	}
	return batchResp, nil
}

func (v *VaultController) Insert(ctx context.Context, request common.InsertRequest, options common.InsertOptions) (*common.InsertResponse, *skyflowError.SkyflowError) {
	// validate insert
	logger.Info(logs.INSERT_TRIGGERED)
	logger.Info(logs.VALIDATE_INSERT_INPUT)
	errs := validation.ValidateInsertRequest(request, options)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "Insert"); errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); errs != nil {
		return nil, errs
	}
	// Initialize the response structure
	var resp common.InsertResponse
	var insertedFields, errors []map[string]interface{}
	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	if options.ContinueOnError {
		// Batch insert handling
		body, bodyErr := helpers.CreateInsertBatchBodyRequest(&request, &options)
		if bodyErr != nil {
			return nil, skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, fmt.Sprintf("%v", bodyErr))
		}
		batchResp, apiErr := v.callBatchInsertAPI(ctx, apiClient, *body)
		logger.Info(logs.INSERT_BATCH_REQUEST_RESOLVED)

		var header http.Header
		if apiErr != nil {
			header, _ = helpers.GetHeader(apiErr)
			logger.Error(logs.INSERT_REQUEST_REJECTED)
			return nil, skyflowError.SkyflowErrorApi(apiErr, header)
		}
		if batchResp != nil {
			if batchResp.Header != nil {
				header = batchResp.Header
			}
			if batchResp.Body != nil {
				for index, record := range batchResp.Body.GetResponses() {
					formattedRecord, parseErr := helpers.GetFormattedBatchInsertRecord(record, index)
					if parseErr != nil {
						return nil, parseErr
					}
					if formattedRecord[constants.SKYFLOW_ID] != nil {
						insertedFields = append(insertedFields, formattedRecord)
					} else {
						formattedRecord[constants.RESPONSE_KEY_REQUEST_ID] = header.Get(constants.REQUEST_KEY)
						formattedRecord[constants.RESPONSE_KEY_HTTP_CODE] = skyflowError.INVALID_INPUT_CODE
						errors = append(errors, formattedRecord)
					}
				}
			}
		}
		logger.Warn(logs.DEPRECATED_RESPONSE_KEY_SKYFLOW_ID)
		logger.Warn(logs.DEPRECATED_FIELD_REQUEST_INDEX)
		resp = common.InsertResponse{
			InsertedFields: insertedFields,
			Errors:         errors,
		}
	} else {
		// Bulk insert handling
		body, bodyErr := helpers.CreateInsertBulkBodyRequest(&request, &options)
		if bodyErr != nil {
			return nil, bodyErr
		}
		bulkResp, bulkErr := v.callBulkInsertAPI(ctx, apiClient, *body, request.Table)
		logger.Info(logs.INSERT_BATCH_REQUEST_RESOLVED)
		if bulkErr != nil {
			header, _ := helpers.GetHeader(bulkErr)
			logger.Error(logs.INSERT_REQUEST_REJECTED)
			return nil, skyflowError.SkyflowErrorApi(bulkErr, header)
		}

		for _, record := range bulkResp.GetRecords() {
			formattedRes := helpers.GetFormattedBulkInsertRecord(*record)
			insertedFields = append(insertedFields, formattedRes)
		}
		logger.Warn(logs.DEPRECATED_RESPONSE_KEY_SKYFLOW_ID)
		resp = common.InsertResponse{InsertedFields: insertedFields}
	}
	logger.Info(logs.INSERT_DATA_SUCCESS)
	return &resp, nil
}

func (v *VaultController) Detokenize(ctx context.Context, request common.DetokenizeRequest, options common.DetokenizeOptions) (*common.DetokenizeResponse, *skyflowError.SkyflowError) {
	//validate detokenize request body & options
	logger.Info(logs.DETOKENIZE_TRIGGERED)
	var detokenizedFields []common.DetokenizeRecordResponse
	var errorFields []common.DetokenizeRecordResponse
	logger.Info(logs.VALIDATE_DETOKENIZE_INPUT)
	er := validation.ValidateDetokenizeRequest(request)
	if er != nil {
		return nil, er
	}
	if er = validation.ValidateCustomHeaders(options.CustomHeaders, "Detokenize"); er != nil {
		return nil, er
	}
	if er = validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); er != nil {
		return nil, er
	}

	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}

	payload := helpers.GetDetokenizePayload(request, options)
	detokenizeApiRes, apiErr := apiClient.Tokens.WithRawResponse.RecordServiceDetokenize(ctx, v.Config.VaultId, &payload)
	var header http.Header

	if apiErr != nil {
		logger.Error(logs.DETOKENIZE_REQUEST_REJECTED)
		header, _ = helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	if detokenizeApiRes != nil {
		if detokenizeApiRes.Header != nil {
			header = detokenizeApiRes.Header
		}
	}
	logger.Info(logs.DETOKENIZE_REQUEST_RESOLVED)
	if detokenizeApiRes != nil && detokenizeApiRes.Body != nil {
		records := detokenizeApiRes.Body.Records
		for _, record := range records {
			if record.Error != nil {
				token := ""
				if record.GetToken() != nil {
					token = *record.GetToken()
				}
				fieldErr := common.DetokenizeRecordResponse{
					Token:     token,
					Error:     *record.GetError(),
					RequestId: header.Get(constants.REQUEST_KEY),
				}
				errorFields = append(errorFields, fieldErr)
			} else {
				valueType := ""
				if record.ValueType != nil {
					valueType = string(*record.ValueType)
				}
				token := ""
				if record.GetToken() != nil {
					token = *record.GetToken()
				}
				value := ""
				if record.GetValue() != nil {
					value = *record.GetValue()
				}
				rec := common.DetokenizeRecordResponse{
					Type:  valueType,
					Token: token,
					Value: value,
				}
				detokenizedFields = append(detokenizedFields, rec)
			}
		}
	}
	return &common.DetokenizeResponse{
		DetokenizedFields: detokenizedFields,
		Errors:            errorFields,
	}, nil
}

func (v *VaultController) Get(ctx context.Context, request common.GetRequest, options common.GetOptions) (*common.GetResponse, *skyflowError.SkyflowError) {
	// Get validate logic here
	logger.Info(logs.GET_TRIGGERED)
	logger.Info(logs.VALIDATE_GET_INPUT)
	errs := validation.ValidateGetRequest(request, options)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "Get"); errs != nil {
		return nil, errs
	}
	if er := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); er != nil {
		return nil, er
	}
	var data []map[string]interface{}
	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	req := vaultapis.RecordServiceBulkGetRecordRequest{}
	var ids []*string
	for _, s := range request.Ids {
		str := s
		ids = append(ids, &str)
	}
	req.SkyflowIds = ids

	if options.RedactionType != "" {
		redaction, _ := vaultapis.NewRecordServiceBulkGetRecordRequestRedactionFromString(string(options.RedactionType))
		req.Redaction = &redaction
	}

	if options.Offset != "" {
		req.Offset = &options.Offset
	}
	if options.Limit != "" {
		req.Limit = &options.Limit
	}
	if options.ColumnName != "" {
		req.ColumnName = &options.ColumnName
	}
	if options.ColumnValues != nil {
		var values []*string
		for _, s := range options.ColumnValues {
			str := s
			values = append(values, &str)
		}
		req.ColumnValues = values
	}
	if options.OrderBy != "" {
		orderBy, _ := vaultapis.NewRecordServiceBulkGetRecordRequestOrderByFromString(string(options.OrderBy))
		req.OrderBy = &orderBy
	}
	if options.DownloadUrl {
		t := true
		req.DownloadUrl = &t
	} else if options.DownloadURL {
		logger.Warn(logs.DEPRECATED_FIELD_DOWNLOAD_URL)
		t := true
		req.DownloadUrl = &t
	}
	if options.ReturnTokens {
		req.Tokenization = &options.ReturnTokens
	} else {
		tokens := false
		req.Tokenization = &tokens
	}
	if options.Fields != nil {
		var fields []*string
		for _, s := range options.Fields {
			str := s
			fields = append(fields, &str)
		}
		req.Fields = fields
	}

	// Execute the query
	getApiRes, apiErr := apiClient.Records.WithRawResponse.RecordServiceBulkGetRecord(ctx, v.Config.VaultId, request.Table, &req)
	if apiErr != nil {
		logger.Error(logs.GET_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	logger.Info(logs.GET_REQUEST_RESOLVED)
	logger.Warn(logs.DEPRECATED_RESPONSE_KEY_SKYFLOW_ID)
	if getApiRes != nil && getApiRes.Body != nil {
		records := getApiRes.Body.GetRecords()
		if len(records) > 0 {
			for _, record := range records {
				data = append(data, helpers.GetFormattedGetRecord(*record))
			}
		}
	}
	logger.Info(logs.GET_SUCCESS)
	return &common.GetResponse{Data: data}, nil
}

func (v *VaultController) Delete(ctx context.Context, request common.DeleteRequest, options common.DeleteOptions) (*common.DeleteResponse, *skyflowError.SkyflowError) {
	// Delete validate logic here
	logger.Info(logs.DELETE_TRIGGERED)
	logger.Info(logs.VALIDATE_DELETE_INPUT)
	errs := validation.ValidateDeleteRequest(request)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "Delete"); errs != nil {
		return nil, errs
	}
	if er := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); er != nil {
		return nil, er
	}

	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	reqBody := vaultapis.RecordServiceBulkDeleteRecordBody{}
	reqBody.SkyflowIds = request.Ids
	deleteApiRes, apiErr := apiClient.Records.WithRawResponse.RecordServiceBulkDeleteRecord(ctx, v.Config.VaultId, request.Table, &reqBody)

	if apiErr != nil {
		logger.Error(logs.DELETE_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	logger.Info(logs.DELETE_REQUEST_RESOLVED)
	logger.Info(logs.DELETE_SUCCESS)
	deleteRes := &common.DeleteResponse{}
	if deleteApiRes != nil && deleteApiRes.Body != nil {
		deleteRes.DeletedIds = deleteApiRes.Body.GetRecordIdResponse()
	}
	return deleteRes, nil
}

func (v *VaultController) Query(ctx context.Context, queryRequest common.QueryRequest, options common.QueryOptions) (*common.QueryResponse, *skyflowError.SkyflowError) {
	// validate the query request
	logger.Info(logs.QUERY_TRIGGERED)
	logger.Info(logs.VALIDATE_QUERY_INPUT)
	errs := validation.ValidateQueryRequest(queryRequest)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "Query"); errs != nil {
		return nil, errs
	}
	if er := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); er != nil {
		return nil, er
	}
	var fields []map[string]interface{}

	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	body := vaultapis.QueryServiceExecuteQueryBody{}
	body.Query = &queryRequest.Query
	queryApiRes, apiErr := apiClient.Query.WithRawResponse.QueryServiceExecuteQuery(ctx, v.Config.VaultId, &body)
	if apiErr != nil {
		logger.Error(logs.QUERY_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	queryRes := &common.QueryResponse{}
	if queryApiRes.Body != nil && queryApiRes.Body.GetRecords() != nil {
		for _, record := range queryApiRes.Body.GetRecords() {
			fields = append(fields, helpers.GetFormattedQueryRecord(*record))
		}
		queryRes.Fields = fields
	}
	logger.Warn(logs.DEPRECATED_RESPONSE_KEY_SKYFLOW_ID)
	logger.Warn(logs.DEPRECATED_RESPONSE_KEY_TOKENIZED_DATA)
	logger.Info(logs.QUERY_REQUEST_RESOLVED)
	logger.Info(logs.QUERY_SUCCESS)
	return queryRes, nil
}

func (v *VaultController) Update(ctx context.Context, request common.UpdateRequest, options common.UpdateOptions) (*common.UpdateResponse, *skyflowError.SkyflowError) {
	// Update validate logic here
	logger.Info(logs.UPDATE_TRIGGERED)
	logger.Info(logs.VALIDATE_UPDATE_INPUT)
	errs := validation.ValidateUpdateRequest(request, options)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "Update"); errs != nil {
		return nil, errs
	}
	if er := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); er != nil {
		return nil, er
	}
	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	payload := vaultapis.RecordServiceUpdateRecordBody{}
	tokenMode, tokenError := helpers.SetTokenMode(options.TokenMode)
	if tokenError != nil {
		return nil, skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, skyflowError.INVALID_BYOT)
	}
	payload.Byot = tokenMode
	payload.Tokenization = &options.ReturnTokens
	record := vaultapis.V1FieldRecords{}
	skyflowId, _ := helpers.GetSkyflowID(request.Data)
	logger.Warn(logs.DEPRECATED_DATA_KEY_SKYFLOW_ID)
	delete(request.Data, constants.SKYFLOW_ID)
	delete(request.Data, constants.API_SKYFLOW_ID) // backward compat
	record.Fields = request.Data
	if request.Tokens != nil {
		record.Tokens = request.Tokens
	}
	payload.Record = &record
	updateApiRes, apiErr := apiClient.Records.WithRawResponse.RecordServiceUpdateRecord(ctx, v.Config.VaultId, request.Table, skyflowId, &payload)

	if apiErr != nil {
		logger.Error(logs.UPDATE_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	logger.Info(logs.UPDATE_REQUEST_RESOLVED)
	updateRes := &vaultapis.V1UpdateRecordResponse{}
	var id *string
	if updateApiRes.Body != nil && updateApiRes.Body.GetSkyflowId() != nil {
		updateRes = updateApiRes.Body
		id = updateApiRes.Body.GetSkyflowId()
	}
	res := helpers.GetFormattedUpdateRecord(*updateRes)
	logger.Info(logs.UPDATE_SUCCESS)
	var updatedField map[string]interface{}
	updatedField = make(map[string]interface{})
	updatedField = res
	if id != nil {
		updatedField[constants.SKYFLOW_ID] = *id
		updatedField[constants.UPDATE_SKYFLOW_ID] = *id // backward compat
		logger.Warn(logs.DEPRECATED_RESPONSE_KEY_SKYFLOW_ID_UPDATE)
	}
	return &common.UpdateResponse{
		UpdatedField: updatedField,
		Errors:       nil,
	}, nil
}

func (v *VaultController) Tokenize(ctx context.Context, request []common.TokenizeRequest, options common.TokenizeOptions) (*common.TokenizeResponse, *skyflowError.SkyflowError) {
	// Update validate logic here
	logger.Info(logs.TOKENIZE_TRIGGERED)
	logger.Info(logs.VALIDATE_TOKENIZE_INPUT)
	err := validation.ValidateTokenizeRequest(request)
	if err != nil {
		return nil, err
	}
	if err = validation.ValidateCustomHeaders(options.CustomHeaders, "Tokenize"); err != nil {
		return nil, err
	}
	if err := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); err != nil {
		return nil, err
	}
	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	payload := helpers.GetTokenizePayload(request)
	tokenizeApiRes, apiErr := apiClient.Tokens.WithRawResponse.RecordServiceTokenize(ctx, v.Config.VaultId, &payload)

	if apiErr != nil {
		logger.Error(logs.TOKENIZE_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(apiErr)
		return nil, skyflowError.SkyflowErrorApi(apiErr, header)
	}
	tokenizeRes := &vaultapis.V1TokenizeResponse{}
	if tokenizeApiRes.Body != nil {
		tokenizeRes = tokenizeApiRes.Body
	}
	logger.Info(logs.TOKENIZE_SUCCESS)
	return helpers.ParseTokenizeResponse(*tokenizeRes), nil
}

func (v *VaultController) UploadFile(ctx context.Context, request common.FileUploadRequest, options common.FileUploadOptions) (*common.FileUploadResponse, *skyflowError.SkyflowError) {
	logger.Info(logs.UPLOAD_FILE_TRIGGERED)
	logger.Info(logs.VALIDATE_FILE_UPLOAD_INPUT)
	// validate the request
	errs := validation.ValidateFileUploadRequest(request)
	if errs != nil {
		return nil, errs
	}
	if errs = validation.ValidateCustomHeaders(options.CustomHeaders, "UploadFile"); errs != nil {
		return nil, errs
	}
	if err := validation.ValidateCustomHeaders(v.CustomHeaders, constants.CLIENT_HEADER_MESSAGE_PREFIX); err != nil {
		return nil, err
	}

	apiClient, prepErr := v.prepare(ctx, options.CustomHeaders)
	if prepErr != nil {
		return nil, prepErr
	}
	file, fileObjError := helpers.GetFileForFileUpload(request)
	if fileObjError != nil {
		return nil, skyflowError.NewSkyflowError(skyflowError.INVALID_INPUT_CODE, fileObjError.Error())
	}
	if file != nil {
		defer file.Close()
	}
	// create payload
	payload := vaultapis.UploadFileV2Request{}
	payload.File = file
	payload.SkyflowId = &request.SkyflowId
	payload.ColumnName = request.ColumnName
	payload.TableName = request.Table

	fileResp, fileErr := apiClient.Records.WithRawResponse.UploadFileV2(ctx, v.Config.VaultId, &payload)

	if fileErr != nil {
		logger.Error(logs.UPLOAD_FILE_REQUEST_REJECTED)
		header, _ := helpers.GetHeader(fileErr)
		return nil, skyflowError.SkyflowErrorApi(fileErr, header)
	}
	logger.Info(logs.UPLOAD_FILE_REQUEST_RESOLVED)
	resp := &common.FileUploadResponse{}
	if fileResp.Body != nil {
		if id := fileResp.Body.GetSkyflowId(); id != nil {
			resp.SkyflowId = *id
		}
	}
	return resp, nil
}
