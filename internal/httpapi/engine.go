package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// HealthPath is the URL used to check that the service is up.
const HealthPath = "/healthz"

// docsTitle is the heading shown on the API reference page.
const docsTitle = "UltraFinance Routing Service API"

// EngineConfig holds the trusted proxy list and compression size for the web server.
type EngineConfig struct {
	TrustedProxies []string
	GzipThreshold  int
}

// NewEngine creates the web server with request IDs, crash recovery, request logging and compression.
func NewEngine(log *zap.Logger, cfg EngineConfig) (*gin.Engine, error) {
	e := gin.New()
	e.UseRawPath = true
	e.UnescapePathValues = false
	e.RedirectTrailingSlash = false
	e.HandleMethodNotAllowed = true
	if err := e.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, fmt.Errorf("httpapi: trusted proxies: %w", err)
	}
	e.Use(
		middleware.RequestID(),
		middleware.Recovery(log),
		middleware.RequestLoggerWithHealthPaths(log, HealthPath),
		middleware.Gzip(cfg.GzipThreshold),
	)
	return e, nil
}

// Timeout stops a request after the given time and replies with a timeout error if nothing was sent yet.
func Timeout(d time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && !c.Writer.Written() {
			c.AbortWithStatus(http.StatusGatewayTimeout)
		}
	}
}
