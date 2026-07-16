// SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/stmcginnis/gofish/schemas"
	ctrl "sigs.k8s.io/controller-runtime"
)

// SupermicroRedfishBMC is the Supermicro-specific implementation of the BMC interface.
type SupermicroRedfishBMC struct {
	*RedfishBaseBMC
}

// SetBootOverride sets the boot device to network boot for the next system boot
// on Supermicro hardware. Newer Supermicro BMCs require BootSourceOverrideMode=UEFI
// to be sent explicitly for the override to take effect; older boards (e.g.
// X10-series with Redfish ComputerSystem v1_3_0) don't expose the property at
// all and reject the whole PATCH when it's included.
func (r *SupermicroRedfishBMC) SetBootOverride(ctx context.Context, systemURI string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}

	setBoot := &schemas.Boot{
		BootSourceOverrideEnabled: schemas.OnceBootSourceOverrideEnabled,
		BootSourceOverrideTarget:  schemas.PxeBootSource,
	}
	if system.Boot.BootSourceOverrideMode != "" {
		setBoot.BootSourceOverrideMode = schemas.UEFIBootSourceOverrideMode
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(2).Info("Setting PXE boot once (Supermicro)", "SystemURI", systemURI, "Boot settings", setBoot)
	if err := system.SetBoot(setBoot); err != nil {
		return fmt.Errorf("failed to set the boot order: %w", err)
	}
	return nil
}

// --- Firmware upgrade overrides ---

// supermicroBuildRequestBody builds the SimpleUpdate request body. Supermicro's
// UpdateService rejects the standard "ForceUpdate" property (Base.1.10.PropertyUnknown)
// and requires "Targets" to be present, so ForceUpdate is never sent and Targets
// is always populated — by the caller when known, otherwise resolved to the
// single managed Manager (BMC updates) or ComputerSystem (BIOS updates).
func (r *SupermicroRedfishBMC) supermicroBuildRequestBody(parameters *schemas.UpdateServiceSimpleUpdateParameters) *SimpleUpdateRequestBody {
	body := &SimpleUpdateRequestBody{}
	body.ImageURI = parameters.ImageURI
	body.Password = parameters.Password
	body.Username = parameters.Username
	body.Targets = parameters.Targets
	body.TransferProtocol = parameters.TransferProtocol
	// ForceUpdate intentionally omitted: Supermicro rejects it as an unknown property.
	return body
}

// ensureTargets guarantees parameters.Targets is non-empty. Supermicro's
// SimpleUpdate action requires Targets; when the caller did not supply one,
// default to the URI of the single managed resource of the given kind
// ("manager" for BMC firmware, "system" for BIOS firmware).
func (r *SupermicroRedfishBMC) ensureTargets(ctx context.Context, parameters *schemas.UpdateServiceSimpleUpdateParameters, kind string) error {
	if len(parameters.Targets) > 0 {
		return nil
	}
	switch kind {
	case "manager":
		manager, err := r.GetManager("")
		if err != nil {
			return fmt.Errorf("failed to resolve manager for Supermicro SimpleUpdate Targets: %w", err)
		}
		parameters.Targets = []string{manager.ODataID}
	case "system":
		systems, err := r.GetSystems(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve system for Supermicro SimpleUpdate Targets: %w", err)
		}
		if len(systems) == 0 {
			return fmt.Errorf("no systems found to use as Supermicro SimpleUpdate Targets")
		}
		parameters.Targets = []string{systems[0].URI}
	}
	return nil
}

// supermicroExtractTaskMonitorURI reads the task monitor URI from the Location
// header (standard Redfish behavior on Supermicro BMCs), falling back to the
// @odata.id field in the response body for older firmware that omits the header.
func (r *SupermicroRedfishBMC) supermicroExtractTaskMonitorURI(response *http.Response) (string, error) {
	if loc := response.Header.Get("Location"); loc != "" {
		return loc, nil
	}

	rawBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read the response body: %w", err)
	}

	var tResp struct {
		OdataID string `json:"@odata.id,omitempty"`
	}
	if len(rawBody) > 0 {
		if err = json.Unmarshal(rawBody, &tResp); err != nil {
			return "", fmt.Errorf("failed to unmarshal task monitor response: %w", err)
		}
		if tResp.OdataID != "" {
			return tResp.OdataID, nil
		}
	}

	return "", fmt.Errorf("unable to extract task monitor URI from Supermicro response")
}

// supermicroParseTaskDetails parses a standard Redfish Task resource. Supermicro
// does not wrap the task in an OEM envelope, so a plain unmarshal suffices.
func (r *SupermicroRedfishBMC) supermicroParseTaskDetails(_ context.Context, taskMonitorResponse *http.Response) (*schemas.Task, error) {
	task := &schemas.Task{}
	rawBody, err := io.ReadAll(taskMonitorResponse.Body)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(rawBody, &task); err != nil {
		return nil, err
	}
	return task, nil
}

func (r *SupermicroRedfishBMC) UpgradeBiosVersion(ctx context.Context, _ string, parameters *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	if err := r.ensureTargets(ctx, parameters, "system"); err != nil {
		return "", false, err
	}
	return upgradeVersion(ctx, r.RedfishBaseBMC, parameters, r.supermicroBuildRequestBody, r.supermicroExtractTaskMonitorURI)
}

func (r *SupermicroRedfishBMC) GetBiosUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, r.supermicroParseTaskDetails)
}

func (r *SupermicroRedfishBMC) UpgradeBMCVersion(ctx context.Context, _ string, parameters *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	if err := r.ensureTargets(ctx, parameters, "manager"); err != nil {
		return "", false, err
	}
	return upgradeVersion(ctx, r.RedfishBaseBMC, parameters, r.supermicroBuildRequestBody, r.supermicroExtractTaskMonitorURI)
}

func (r *SupermicroRedfishBMC) GetBMCUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, r.supermicroParseTaskDetails)
}

// CheckBMCPendingComponentUpgrade checks for staged component upgrades on
// Supermicro. Unlike Dell/HPE, Supermicro does not populate the Redfish
// "Staged" flag on SoftwareInventory entries; instead it exposes dedicated
// staging slots (e.g. "Staging_BMC", "Staging_BIOS") whose Version is
// "Not Present" when empty and set to the staged image's version when a
// firmware image has been staged for later activation. A pending upgrade is
// therefore detected by a populated staging slot for the component.
func (r *SupermicroRedfishBMC) CheckBMCPendingComponentUpgrade(ctx context.Context, componentType ComponentType) (bool, error) {
	if componentType != ComponentTypeBMC && componentType != ComponentTypeBIOS {
		return false, fmt.Errorf("unsupported component type: %q", componentType)
	}
	return checkPendingComponentUpgrade(ctx, r.RedfishBaseBMC, componentType,
		r.supermicroGetComponentFilters, r.supermicroMatchesComponentFilter, r.supermicroCheckPending)
}

// supermicroGetComponentFilters returns the staging-slot identifiers for the
// component type. Supermicro names staging slots "Staging_<component>".
func (r *SupermicroRedfishBMC) supermicroGetComponentFilters(componentType ComponentType) []string {
	switch componentType {
	case ComponentTypeBMC:
		return []string{"Staging_BMC"}
	case ComponentTypeBIOS:
		return []string{"Staging_BIOS"}
	default:
		return []string{}
	}
}

// supermicroMatchesComponentFilter matches the inventory entry's Id against the
// staging-slot filters. Matching on Id (not Name) avoids false positives from
// other slots whose Name contains the component name (e.g. "BMC Staging").
func (r *SupermicroRedfishBMC) supermicroMatchesComponentFilter(fw *schemas.SoftwareInventory, filters []string) bool {
	idUpper := strings.ToUpper(fw.ID)
	for _, filter := range filters {
		if strings.Contains(idUpper, strings.ToUpper(filter)) {
			return true
		}
	}
	return false
}

// supermicroCheckPending reports whether a staging slot is populated.
// Supermicro leaves the Version as "Not Present" when no image is staged and
// sets it to the staged image's version otherwise; the Redfish "Staged" flag
// is not used by Supermicro and is always false.
func (r *SupermicroRedfishBMC) supermicroCheckPending(fw *schemas.SoftwareInventory) bool {
	return fw.Version != "" && !strings.EqualFold(fw.Version, "Not Present")
}
