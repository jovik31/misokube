package server

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

func SetupRouter(token string) *gin.Engine {
	r := gin.Default()
	// This operator endpoint is reached directly through a local port-forward.
	_ = r.SetTrustedProxies(nil)

	r.GET("/health", HealthHandler)
	r.POST("/tenant", bearerAuth(token), CreateTenantHandler)

	return r
}

func bearerAuth(expected string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Successful provisioning returns a virtual administrator kubeconfig.
		c.Header("Cache-Control", "no-store")
		scheme, provided, _ := strings.Cut(c.GetHeader("Authorization"), " ")
		if len(c.Request.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") ||
			expected == "" || len(provided) != len(expected) ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			c.Header("WWW-Authenticate", "Bearer")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}
