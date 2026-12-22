package client

import (
	"context"
	"sync"

	"github.com/skyflowapi/skyflow-go/v2/internal/vault/controller"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
	skyflowError "github.com/skyflowapi/skyflow-go/v2/utils/error"
	"github.com/skyflowapi/skyflow-go/v2/utils/logger"
)

type connectionService struct {
	config     *common.ConnectionConfig
	logLevel   *logger.LogLevel
	controller *controller.ConnectionController
	// mu guards controller, which Skyflow.Connection replaces while other goroutines may
	// be calling through this service.
	mu sync.Mutex
}

func (c *connectionService) setController(ctrl *controller.ConnectionController) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.controller = ctrl
}

func (c *connectionService) currentController() *controller.ConnectionController {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.controller
}

func (c *connectionService) Invoke(ctx context.Context, request common.InvokeConnectionRequest) (*common.InvokeConnectionResponse, *skyflowError.SkyflowError) {
	res, err := c.currentController().Invoke(ctx, request)
	if err != nil {
		return nil, err
	}
	return res, nil
}
