package server

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"tenant-api/k8s"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/util/validation"
)

type CreateTenantRequest struct {
	Name  string `json:"name"`
	Zones int    `json:"zones"`
}

var provisioning sync.Map

func HealthHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "ok",
	})
}

func CreateTenantHandler(c *gin.Context) {
	var req CreateTenantRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": err.Error(),
		})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if errors := validation.IsDNS1123Label(req.Name); len(errors) != 0 {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("name must be a valid Kubernetes DNS label: %s", strings.Join(errors, "; ")),
		})
		return
	}
	if len(req.Name) > 53 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must contain at most 53 characters for its Helm release"})
		return
	}
	if req.Zones < 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "zones must be at least 1"})
		return
	}
	if req.Name == "default" || strings.HasPrefix(req.Name, "kube-") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "this tenant name is reserved"})
		return
	}
	if _, inProgress := provisioning.LoadOrStore(req.Name, struct{}{}); inProgress {
		c.JSON(http.StatusConflict, gin.H{"error": "this tenant is already being provisioned"})
		return
	}
	defer provisioning.Delete(req.Name)

	externalHost, hostAPI, err := k8s.VClusterEndpoints()
	if err != nil {
		log.Println("Tenant API endpoints:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "vCluster endpoints are misconfigured"})
		return
	}

	log.Println("Tenant request:", req)

	client, err := k8s.NewClient()
	if err != nil {
		log.Println("Client Error", err)
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	namespace := "misokube-" + req.Name
	if errors := validation.IsDNS1123Label(namespace); len(errors) != 0 {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("generated namespace is invalid: %s", strings.Join(errors, "; ")),
		})
		return
	}
	if err := k8s.CheckNamespace(c.Request.Context(), client, namespace, req.Name); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	if err := k8s.CheckVClusterStorage(c.Request.Context(), client, req.Name, namespace); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err := k8s.CheckVClusterUpgrade(c.Request.Context(), req.Name, namespace); err != nil {
		if errors.Is(err, k8s.ErrVClusterUpgrade) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		log.Println("vCluster version check:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not verify the vCluster chart version"})
		return
	}

	dynClient, err := k8s.NewDynamicClient()
	if err != nil {
		log.Println("Dynamic Client Error:", err)
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	err = k8s.EnsureTenant(c.Request.Context(), dynClient, req.Name, req.Zones)
	if err != nil {
		log.Println("Create CRD Error:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if err := k8s.WaitTenantAssigned(c.Request.Context(), dynClient, req.Name, 3*time.Minute); err != nil {
		log.Println("Tenant assignment error:", err)
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	nodePort, err := k8s.VClusterNodePort(c.Request.Context(), client, req.Name, namespace)
	if err != nil {
		log.Println("NodePort allocation error:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	err = k8s.InstallVCluster(c.Request.Context(), req.Name, namespace, externalHost, hostAPI, nodePort)
	if err != nil {
		if errors.Is(err, k8s.ErrVClusterUpgrade) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		log.Println("vCluster creation error:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if err := k8s.WaitVClusterReady(c.Request.Context(), client, req.Name, namespace, 5*time.Minute); err != nil {
		log.Println("vCluster readiness error:", err)
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": err.Error()})
		return
	}

	nodePort, err = k8s.VClusterNodePort(c.Request.Context(), client, req.Name, namespace)
	if err != nil || nodePort == 0 {
		log.Printf("vCluster %s/%s HTTPS NodePort: port=%d, error=%v", namespace, req.Name, nodePort, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the vCluster Service has no assigned HTTPS NodePort"})
		return
	}
	endpoint := "https://" + net.JoinHostPort(externalHost, strconv.Itoa(int(nodePort)))
	kubeconfig, err := k8s.GetVClusterKubeconfig(c.Request.Context(), client, req.Name, namespace, endpoint)
	if err != nil {
		log.Println("vCluster kubeconfig error:", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"tenant":     req.Name,
		"namespace":  namespace,
		"endpoint":   endpoint,
		"kubeconfig": kubeconfig,
	})
}
