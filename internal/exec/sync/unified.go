package sync

import (
	"fmt"

	"github.com/jeeftor/caddy-dns-sync/internal/api"
	"github.com/jeeftor/caddy-dns-sync/internal/logging"
)

// CommonSyncOptions contains common options for unified sync operations
type CommonSyncOptions struct {
	BaseSyncOptions
}

// UnifiedSyncResult contains the results of syncing to both systems
type UnifiedSyncResult struct {
	HostnameMap     map[string]string
	UnboundResult   *SyncResult
	AdguardResult   *AdguardSyncResult
	SyncedToUnbound bool
	SyncedToAdguard bool
	UnboundError    error
	AdguardError    error
}

// UnifiedCaddySync performs sync to both UnboundDNS and AdguardHome
func UnifiedCaddySync(
	unboundClient *api.Client,
	adguardClient *api.AdguardClient,
	options CommonSyncOptions,
) (*UnifiedSyncResult, error) {
	result := &UnifiedSyncResult{
		SyncedToUnbound: unboundClient != nil,
		SyncedToAdguard: adguardClient != nil,
	}

	// Fetch hostname map from Caddy once (shared by both syncs)
	caddyClient := api.NewCaddyClient(options.CaddyServerIP, options.CaddyServerPort)
	caddyClient.AdminHost = options.CaddyAdminHost
	hostnameMap, err := caddyClient.GetHostnameMap()
	if err != nil {
		logging.Error("Error fetching Caddy hostnames", "error", err)
		return nil, fmt.Errorf("error fetching Caddy hostnames: %w", err)
	}

	// DNS overrides/rewrites must point to the Caddy server IP, not the upstream backend.
	NormalizeHostnameMapToCaddyIP(hostnameMap, options.CaddyServerIP)

	result.HostnameMap = hostnameMap

	if len(hostnameMap) == 0 {
		logging.Warn("No hostnames found in Caddy config")
		return result, nil
	}

	// Sync to UnboundDNS if client provided
	if unboundClient != nil {
		logging.Info("Starting UnboundDNS sync", "hostnames", len(hostnameMap))

		unboundOptions := CaddySyncOptions{
			BaseSyncOptions: options.BaseSyncOptions,
		}

		// Use existing sync function but with pre-fetched hostname map
		unboundResult, err := syncCaddyWithUnboundInternal(unboundClient, unboundOptions, hostnameMap)
		if err != nil {
			logging.Error("UnboundDNS sync failed", "error", err)
			result.UnboundError = err
		} else {
			result.UnboundResult = unboundResult
			logging.Info("UnboundDNS sync completed successfully",
				"added", len(unboundResult.ToAdd),
				"updated", len(unboundResult.ToUpdate),
				"removed", len(unboundResult.ToRemove))
		}
	}

	// Sync to AdguardHome if client provided
	if adguardClient != nil {
		logging.Info("Starting AdguardHome sync", "hostnames", len(hostnameMap))

		adguardOptions := CaddyAdguardSyncOptions{
			BaseSyncOptions: options.BaseSyncOptions,
		}

		// Use existing sync function but with pre-fetched hostname map
		adguardResult, err := syncCaddyWithAdguardInternal(adguardClient, adguardOptions, hostnameMap)
		if err != nil {
			logging.Error("AdguardHome sync failed", "error", err)
			result.AdguardError = err
		} else {
			result.AdguardResult = adguardResult
			logging.Info("AdguardHome sync completed successfully",
				"added", len(adguardResult.ToAdd),
				"updated", len(adguardResult.ToUpdate),
				"removed", len(adguardResult.ToRemove))
		}
	}

	// Check for any errors
	if result.UnboundError != nil || result.AdguardError != nil {
		var errorMsg string
		if result.UnboundError != nil && result.AdguardError != nil {
			errorMsg = fmt.Sprintf("both UnboundDNS (%v) and AdguardHome (%v) sync failed",
				result.UnboundError, result.AdguardError)
		} else if result.UnboundError != nil {
			errorMsg = fmt.Sprintf("UnboundDNS sync failed: %v", result.UnboundError)
		} else {
			errorMsg = fmt.Sprintf("AdguardHome sync failed: %v", result.AdguardError)
		}
		return result, fmt.Errorf("%s", errorMsg)
	}

	return result, nil
}

// syncCaddyWithUnboundInternal is an internal version that accepts pre-fetched hostname map
func syncCaddyWithUnboundInternal(
	unboundClient *api.Client,
	options CaddySyncOptions,
	hostnameMap map[string]string,
) (*SyncResult, error) {
	// Get existing overrides from Unbound
	existingOverrides, err := unboundClient.GetOverrides()
	if err != nil {
		return nil, fmt.Errorf("error fetching overrides: %w", err)
	}

	// Organize overrides for easier processing
	syncCreatedOverrides, otherOverrides := OrganizeOverridesByOwnership(
		existingOverrides, options.EntryDescription, options.LegacyDescriptions,
	)

	// Process changes (logic from caddy.go)
	var toAdd, toUpdate, toUpdateDesc []string

	for hostname, serverIP := range hostnameMap {
		if !IsFQDN(hostname) {
			continue
		}

		override, existsInSync := syncCreatedOverrides[hostname]
		_, existsOther := otherOverrides[hostname]

		if !existsInSync && !existsOther {
			toAdd = append(toAdd, hostname)
		} else if !existsInSync && existsOther {
			if options.Verbose {
				logging.Info("Hostname already exists (not created by sync)", "hostname", hostname)
			}
		} else if existsInSync {
			needsUpdate := override.Server != serverIP
			needsDescUpdate := override.Description != options.EntryDescription

			if needsUpdate {
				toUpdate = append(toUpdate, hostname)
			} else if needsDescUpdate {
				toUpdateDesc = append(toUpdateDesc, hostname)
			}
		}
	}

	// Find entries to remove
	var toRemove []string
	for hostname := range syncCreatedOverrides {
		if _, exists := hostnameMap[hostname]; !exists {
			toRemove = append(toRemove, hostname)
		}
	}

	// Apply changes if not dry run
	changesApplied := false
	var applyFailed bool
	var failedHostnames []string
	if !options.DryRun {
		changesApplied, applyFailed, failedHostnames = applyUnboundChanges(
			unboundClient,
			unboundSyncOptions{
				EntryDescription: options.EntryDescription,
			},
			hostnameMap,
			syncCreatedOverrides,
			toAdd,
			toUpdate,
			toUpdateDesc,
			toRemove,
		)
	}

	result := &SyncResult{
		HostnameMap:     hostnameMap,
		ToAdd:           toAdd,
		ToUpdate:        toUpdate,
		ToUpdateDesc:    toUpdateDesc,
		ToRemove:        toRemove,
		ChangesApplied:  changesApplied,
		SyncOverrides:   syncCreatedOverrides,
		OtherOverrides:  otherOverrides,
		ExistingCount:   len(existingOverrides),
		FailedHostnames: failedHostnames,
		ApplyFailed:     applyFailed,
	}
	if err := unboundSyncOutcomeError(result); err != nil {
		return result, err
	}
	return result, nil
}

// syncCaddyWithAdguardInternal is an internal version that accepts pre-fetched hostname map
func syncCaddyWithAdguardInternal(
	adguardClient *api.AdguardClient,
	options CaddyAdguardSyncOptions,
	hostnameMap map[string]string,
) (*AdguardSyncResult, error) {
	// Get existing rewrites from AdguardHome
	existingRewrites, err := adguardClient.ListRewrites()
	if err != nil {
		return nil, fmt.Errorf("error fetching AdguardHome rewrites: %w", err)
	}

	owned, err := loadAdguardOwnership(options.OwnershipPath)
	if err != nil {
		return nil, err
	}
	// A matching answer is not proof of ownership. Only a current exact state
	// record may enter the mutable set.
	syncCreatedRewrites, otherRewrites, syncRewriteMap := classifyAdguardRewrites(existingRewrites, owned.state)

	// Process changes
	var toAdd, toUpdate []string
	addedDomains := make(map[string]bool)

	for hostname, serverIP := range hostnameMap {
		if !IsFQDN(hostname) || addedDomains[hostname] {
			continue
		}
		addedDomains[hostname] = true

		existingRewrite, existsInSync := syncRewriteMap[hostname]

		existsOther := false
		for _, rewrite := range otherRewrites {
			if rewrite.Domain == hostname {
				existsOther = true
				break
			}
		}

		if !existsInSync && !existsOther {
			toAdd = append(toAdd, hostname)
		} else if !existsInSync && existsOther {
			if options.Verbose {
				logging.Info("Hostname already exists in AdguardHome (not pointing to Caddy)",
					"hostname", hostname)
			}
		} else if existsInSync && existingRewrite.Answer != serverIP {
			toUpdate = append(toUpdate, hostname)
		}
	}

	// Find entries to remove
	var toRemove []string
	for domain := range syncRewriteMap {
		if _, exists := hostnameMap[domain]; !exists {
			toRemove = append(toRemove, domain)
		}
	}

	// Apply changes if not dry run
	changesApplied := false
	var failedHostnames []string
	if !options.DryRun {
		changesApplied, failedHostnames = applyAdguardChanges(
			adguardClient,
			options,
			hostnameMap,
			syncRewriteMap,
			toAdd,
			toUpdate,
			toRemove,
			owned,
		)
	}

	result := &AdguardSyncResult{
		HostnameMap:     hostnameMap,
		ToAdd:           toAdd,
		ToUpdate:        toUpdate,
		ToRemove:        toRemove,
		ChangesApplied:  changesApplied,
		SyncRewrites:    syncCreatedRewrites,
		OtherRewrites:   otherRewrites,
		ExistingCount:   len(existingRewrites),
		FailedHostnames: failedHostnames,
	}
	if err := adguardSyncOutcomeError(result); err != nil {
		return result, err
	}
	return result, nil
}

func adguardSyncOutcomeError(result *AdguardSyncResult) error {
	if len(result.FailedHostnames) > 0 {
		return fmt.Errorf("AdGuard sync has unresolved writes for: %v", result.FailedHostnames)
	}
	return nil
}
