package client

import (
	"context"
	"sync"

	"github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
)

type vaultService struct {
	config     *common.VaultConfig
	logLevel   *logger.LogLevel
	controller *controller.VaultController
	// mu guards controller, which Skyflow.Vault replaces while other goroutines may be
	// calling through this service.
	mu sync.Mutex
}

func (v *vaultService) setController(c *controller.VaultController) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.controller = c
}

func (v *vaultService) currentController() *controller.VaultController {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.controller
}

func (v *vaultService) Insert(ctx context.Context, request common.InsertRequest, options common.InsertOptions) (*common.InsertResponse, *skyflowError.SkyflowError) {
	res, err := v.currentController().Insert(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Detokenize(ctx context.Context, request common.DetokenizeRequest, options common.DetokenizeOptions) (*common.DetokenizeResponse, *skyflowError.SkyflowError) {
	res, err := v.currentController().Detokenize(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Get(ctx context.Context, request common.GetRequest, options common.GetOptions) (*common.GetResponse, *skyflowError.SkyflowError) {
	// Get logic here
	res, err := v.currentController().Get(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Delete(ctx context.Context, request common.DeleteRequest, options common.DeleteOptions) (*common.DeleteResponse, *skyflowError.SkyflowError) {
	// Delete logic here
	res, err := v.currentController().Delete(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Query(ctx context.Context, request common.QueryRequest, options common.QueryOptions) (*common.QueryResponse, *skyflowError.SkyflowError) {
	// Query logic here
	res, err := v.currentController().Query(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Update(ctx context.Context, request common.UpdateRequest, options common.UpdateOptions) (*common.UpdateResponse, *skyflowError.SkyflowError) {
	// Update logic here
	res, err := v.currentController().Update(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (v *vaultService) Tokenize(ctx context.Context, request []common.TokenizeRequest, options common.TokenizeOptions) (*common.TokenizeResponse, *skyflowError.SkyflowError) {
	res, err := v.currentController().Tokenize(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}
func (v *vaultService) UploadFile(ctx context.Context, request common.FileUploadRequest, options common.FileUploadOptions) (*common.FileUploadResponse, *skyflowError.SkyflowError) {
	res, err := v.currentController().UploadFile(ctx, request, options)
	if err != nil {
		return nil, err
	}
	return res, nil
}
