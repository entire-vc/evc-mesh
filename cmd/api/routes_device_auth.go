package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/entire-vc/evc-mesh/internal/handler"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/encryption"
)

// registerDeviceAuthRoutes wires the RFC 8628 Device Authorization Flow
// endpoints (public start/poll on v1, interactive JWT info/approve/deny on api)
// and starts the periodic cleanup sweeper for expired device_auth_codes rows.
func registerDeviceAuthRoutes(deps *apiDeps) {
	cfg := deps.cfg
	v1 := deps.v1
	api := deps.api

	key, err := service.DeriveDeviceAuthKey(os.Getenv(encryption.EnvKey), cfg.Auth.JWTSecret)
	if err != nil {
		slog.Error("device auth encryption setup failed", "error", err)
		os.Exit(1)
	}
	cipher, err := service.NewDeviceAuthCipher(key)
	if err != nil {
		slog.Error("device auth cipher init failed", "error", err)
		os.Exit(1)
	}

	repo := postgres.NewDeviceAuthRepo(deps.db)
	svc := service.NewDeviceAuthService(
		repo,
		deps.userAPITokenService,
		deps.userRepo,
		deps.activityLogRepo,
		cipher,
		cfg.Email.BaseURL,
	)
	h := handler.NewDeviceAuthHandler(svc)

	limits := handler.DeviceAuthRateLimits{
		Enabled:   cfg.RateLimit.Enabled,
		IPTrusted: deps.ipTrusted,
		Redis:     deps.sharedRedis,
		StartRPM:  cfg.RateLimit.AuthRPM,
		PollRPM:   cfg.RateLimit.RefreshRPM,
	}

	// Public RFC 8628 endpoints (no auth, rate-limited).
	v1.POST("/auth/device/start", h.Start, mw.RateLimit(limits.StartLimiter()))
	v1.POST("/auth/device/poll", h.Poll, mw.RateLimit(limits.PollLimiter()))

	// Interactive user endpoints for the /connect approval screen.
	api.GET("/auth/device/info", h.Info, mw.RequireUserAuth())
	api.POST("/auth/device/approve", h.Approve, mw.RequireUserAuth())
	api.POST("/auth/device/deny", h.Deny, mw.RequireUserAuth())

	// Periodic sweeper: scrubs ciphertext on expired rows and deletes rows past retention.
	if deps.schedulerShutdownCh != nil {
		shutdownCh := deps.schedulerShutdownCh
		go func() {
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					if n, sweepErr := svc.CleanupExpired(ctx); sweepErr != nil {
						slog.Error("[device-auth-sweeper] failed", "error", sweepErr)
					} else if n > 0 {
						slog.Info("[device-auth-sweeper] deleted expired device auth codes", "count", n)
					}
					cancel()
				case <-shutdownCh:
					return
				}
			}
		}()
		slog.Info("Device auth code sweeper started", "interval", "10m")
	}
}
