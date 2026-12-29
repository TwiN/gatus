package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/TwiN/gatus/v5/client"
	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	endpointkey "github.com/TwiN/gatus/v5/config/key"
	"github.com/TwiN/gatus/v5/config/remote"
	"github.com/TwiN/gatus/v5/storage/store"
	"github.com/TwiN/gatus/v5/storage/store/common"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"github.com/TwiN/logr"
	"github.com/gofiber/fiber/v2"
)

// EndpointStatuses handles requests to retrieve all EndpointStatus
// Due to how intensive this operation can be on the storage, this function leverages a cache.
func EndpointStatuses(cfg *config.Config) fiber.Handler {
	return func(c *fiber.Ctx) error {
		page, pageSize := extractPageAndPageSizeFromRequest(c, cfg.Storage.MaximumNumberOfResults)
		value, exists := cache.Get(fmt.Sprintf("endpoint-status-%d-%d", page, pageSize))
		var data []byte
		if !exists {
			endpointStatuses, err := store.Get().GetAllEndpointStatuses(paging.NewEndpointStatusParams().WithResults(page, pageSize))
			if err != nil {
				logr.Errorf("[api.EndpointStatuses] Failed to retrieve endpoint statuses: %s", err.Error())
				return c.Status(500).SendString(err.Error())
			}
			// ALPHA: Retrieve endpoint statuses from remote instances
			if endpointStatusesFromRemote, err := getEndpointStatusesFromRemoteInstances(cfg.Remote); err != nil {
				logr.Errorf("[handler.EndpointStatuses] Silently failed to retrieve endpoint statuses from remote: %s", err.Error())
			} else if endpointStatusesFromRemote != nil {
				endpointStatuses = append(endpointStatuses, endpointStatusesFromRemote...)
			}
			// Marshal endpoint statuses to JSON
			data, err = json.Marshal(endpointStatuses)
			if err != nil {
				logr.Errorf("[api.EndpointStatuses] Unable to marshal object to JSON: %s", err.Error())
				return c.Status(500).SendString("unable to marshal object to JSON")
			}
			cache.SetWithTTL(fmt.Sprintf("endpoint-status-%d-%d", page, pageSize), data, cacheTTL)
		} else {
			data = value.([]byte)
		}
		c.Set("Content-Type", "application/json")
		return c.Status(200).Send(data)
	}
}

func getEndpointStatusesFromRemoteInstances(remoteConfig *remote.Config) ([]*endpoint.Status, error) {
	if remoteConfig == nil || len(remoteConfig.Instances) == 0 {
		return nil, nil
	}
	var endpointStatusesFromAllRemotes []*endpoint.Status
	httpClient := client.GetHTTPClient(remoteConfig.ClientConfig)
	for _, instance := range remoteConfig.Instances {
		response, err := httpClient.Get(instance.URL)
		if err != nil {
			// Log the error but continue with other instances
			logr.Errorf("[api.getEndpointStatusesFromRemoteInstances] Failed to retrieve endpoint statuses from %s: %s", instance.URL, err.Error())
			continue
		}
		var endpointStatuses []*endpoint.Status
		if err = json.NewDecoder(response.Body).Decode(&endpointStatuses); err != nil {
			_ = response.Body.Close()
			logr.Errorf("[api.getEndpointStatusesFromRemoteInstances] Failed to decode endpoint statuses from %s: %s", instance.URL, err.Error())
			continue
		}
		_ = response.Body.Close()
		for _, endpointStatus := range endpointStatuses {
			endpointStatus.Name = instance.EndpointPrefix + endpointStatus.Name
			// The key must reflect the prefixed name, otherwise it collides with a
			// local endpoint of the same group/name and the details page (which
			// links by key) resolves against the local store instead of the remote.
			endpointStatus.Key = endpointkey.ConvertGroupAndNameToKey(endpointStatus.Group, endpointStatus.Name)
		}
		endpointStatusesFromAllRemotes = append(endpointStatusesFromAllRemotes, endpointStatuses...)
	}
	// Only return nil, error if no remote instances were successfully processed
	if len(endpointStatusesFromAllRemotes) == 0 && remoteConfig.Instances != nil {
		return nil, fmt.Errorf("failed to retrieve endpoint statuses from all remote instances")
	}
	return endpointStatusesFromAllRemotes, nil
}

// EndpointStatus retrieves a single endpoint.Status by group and endpoint name
func EndpointStatus(cfg *config.Config) fiber.Handler {
	return func(c *fiber.Ctx) error {
		page, pageSize := extractPageAndPageSizeFromRequest(c, cfg.Storage.MaximumNumberOfResults)
		key, err := url.QueryUnescape(c.Params("key"))
		if err != nil {
			logr.Errorf("[api.EndpointStatus] Failed to decode key: %s", err.Error())
			return c.Status(400).SendString("invalid key encoding")
		}
		endpointStatus, err := store.Get().GetEndpointStatusByKey(key, paging.NewEndpointStatusParams().WithResults(page, pageSize).WithEvents(1, cfg.Storage.MaximumNumberOfEvents))
		if err != nil {
			if errors.Is(err, common.ErrEndpointNotFound) {
				// ALPHA: The endpoint may belong to a remote instance (see
				// getEndpointStatusesFromRemoteInstances). Proxy the details
				// request to that instance instead of returning a 404.
				if remoteEndpointStatus, remoteErr := getEndpointStatusFromRemoteInstances(cfg.Remote, key, page, pageSize); remoteErr != nil {
					logr.Errorf("[api.EndpointStatus] Failed to retrieve endpoint status from remote: %s", remoteErr.Error())
				} else if remoteEndpointStatus != nil {
					output, marshalErr := json.Marshal(remoteEndpointStatus)
					if marshalErr != nil {
						logr.Errorf("[api.EndpointStatus] Unable to marshal object to JSON: %s", marshalErr.Error())
						return c.Status(500).SendString("unable to marshal object to JSON")
					}
					c.Set("Content-Type", "application/json")
					return c.Status(200).Send(output)
				}
				return c.Status(404).SendString(err.Error())
			}
			logr.Errorf("[api.EndpointStatus] Failed to retrieve endpoint status: %s", err.Error())
			return c.Status(500).SendString(err.Error())
		}
		if endpointStatus == nil { // XXX: is this check necessary?
			logr.Errorf("[api.EndpointStatus] Endpoint with key=%s not found", key)
			return c.Status(404).SendString("not found")
		}
		output, err := json.Marshal(endpointStatus)
		if err != nil {
			logr.Errorf("[api.EndpointStatus] Unable to marshal object to JSON: %s", err.Error())
			return c.Status(500).SendString("unable to marshal object to JSON")
		}
		c.Set("Content-Type", "application/json")
		return c.Status(200).Send(output)
	}
}

// getEndpointStatusFromRemoteInstances retrieves a single endpoint status from
// the remote instance whose endpoint-prefix matches the given (prefixed) key.
// It returns (nil, nil) when no remote instance owns the key.
func getEndpointStatusFromRemoteInstances(remoteConfig *remote.Config, key string, page, pageSize int) (*endpoint.Status, error) {
	if remoteConfig == nil || len(remoteConfig.Instances) == 0 {
		return nil, nil
	}
	httpClient := client.GetHTTPClient(remoteConfig.ClientConfig)
	for _, instance := range remoteConfig.Instances {
		remoteKey, ok := stripRemoteEndpointPrefix(key, instance.EndpointPrefix)
		if !ok {
			continue
		}
		remoteURL, err := remoteEndpointStatusURL(instance.URL, remoteKey, page, pageSize)
		if err != nil {
			logr.Errorf("[api.getEndpointStatusFromRemoteInstances] Failed to build remote URL from %s: %s", instance.URL, err.Error())
			continue
		}
		response, err := httpClient.Get(remoteURL)
		if err != nil {
			logr.Errorf("[api.getEndpointStatusFromRemoteInstances] Failed to retrieve endpoint status from %s: %s", remoteURL, err.Error())
			continue
		}
		if response.StatusCode != http.StatusOK {
			_ = response.Body.Close()
			continue
		}
		var endpointStatus endpoint.Status
		if err = json.NewDecoder(response.Body).Decode(&endpointStatus); err != nil {
			_ = response.Body.Close()
			logr.Errorf("[api.getEndpointStatusFromRemoteInstances] Failed to decode endpoint status from %s: %s", remoteURL, err.Error())
			continue
		}
		_ = response.Body.Close()
		endpointStatus.Name = instance.EndpointPrefix + endpointStatus.Name
		endpointStatus.Key = endpointkey.ConvertGroupAndNameToKey(endpointStatus.Group, endpointStatus.Name)
		return &endpointStatus, nil
	}
	return nil, nil
}

// stripRemoteEndpointPrefix converts a key as exposed by this instance (with
// the remote instance's endpoint-prefix applied to the endpoint name) back to
// the key the remote instance knows. Keys have the form "<group>_<name>".
func stripRemoteEndpointPrefix(key, endpointPrefix string) (string, bool) {
	separatorIndex := strings.Index(key, "_")
	if separatorIndex < 0 {
		return "", false
	}
	// ConvertGroupAndNameToKey("", prefix) is "_" + sanitize(prefix), which is
	// exactly how the prefix appears inside the name segment of the key.
	sanitizedPrefix := strings.TrimPrefix(endpointkey.ConvertGroupAndNameToKey("", endpointPrefix), "_")
	name := key[separatorIndex+1:]
	if !strings.HasPrefix(name, sanitizedPrefix) {
		return "", false
	}
	return key[:separatorIndex+1] + strings.TrimPrefix(name, sanitizedPrefix), true
}

// remoteEndpointStatusURL derives the single-endpoint status URL from a remote
// instance URL, which is documented as ".../api/v1/endpoints/statuses".
func remoteEndpointStatusURL(instanceURL, remoteKey string, page, pageSize int) (string, error) {
	parsedURL, err := url.Parse(instanceURL)
	if err != nil {
		return "", err
	}
	basePath := strings.TrimSuffix(strings.TrimSuffix(parsedURL.Path, "/"), "/statuses")
	// Keys cannot contain "/" (see config/key), so the key is a single path
	// segment; url.URL.String escapes any remaining special characters.
	parsedURL.Path = basePath + "/" + remoteKey + "/statuses"
	parsedURL.RawPath = ""
	query := parsedURL.Query()
	query.Set("page", strconv.Itoa(page))
	query.Set("pageSize", strconv.Itoa(pageSize))
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String(), nil
}
