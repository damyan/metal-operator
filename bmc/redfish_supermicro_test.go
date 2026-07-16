// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/stmcginnis/gofish/schemas"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func systemJSON(includeBootMode bool) []byte {
	boot := map[string]any{
		"BootSourceOverrideEnabled": "Disabled",
		"BootSourceOverrideTarget":  "None",
		"BootSourceOverrideTarget@Redfish.AllowableValues": []string{
			"None", "Pxe", "Hdd",
		},
	}
	if includeBootMode {
		boot["BootSourceOverrideMode"] = "UEFI"
	}
	sys := map[string]any{
		"@odata.id":   "/redfish/v1/Systems/1",
		"@odata.type": "#ComputerSystem.v1_3_0.ComputerSystem",
		"Id":          "1",
		"Name":        "System 1",
		"UUID":        "00000000-0000-0000-0000-000000000001",
		"Boot":        boot,
	}
	b, _ := json.Marshal(sys)
	return b
}

func supermicroSystemMux(includeBootMode bool) (*http.ServeMux, *json.RawMessage, *sync.Mutex) {
	var (
		mu      sync.Mutex
		patched json.RawMessage
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/redfish/v1/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(serviceRootJSON()) //nolint:errcheck
	})
	mux.HandleFunc("/redfish/v1/Systems/1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			patched = append(json.RawMessage(nil), body...)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(systemJSON(includeBootMode)) //nolint:errcheck
	})
	return mux, &patched, &mu
}

func newTestSupermicroBMC(server *httptest.Server) *SupermicroRedfishBMC {
	base := newTestRedfishBMC(server)
	base.options.ResourcePollingInterval = 10 * time.Millisecond
	base.options.ResourcePollingTimeout = 5 * time.Second
	return &SupermicroRedfishBMC{RedfishBaseBMC: base}
}

var _ = Describe("SupermicroRedfishBMC SetBootOverride", func() {
	const systemURI = "/redfish/v1/Systems/1"

	It("should omit BootSourceOverrideMode when the BMC does not advertise it", func(ctx SpecContext) {
		mux, patched, mu := supermicroSystemMux(false)
		server := httptest.NewServer(mux)
		defer server.Close()

		bmc := newTestSupermicroBMC(server)
		Expect(bmc.SetBootOverride(ctx, systemURI)).To(Succeed())

		mu.Lock()
		body := append(json.RawMessage(nil), *patched...)
		mu.Unlock()
		Expect(body).NotTo(BeEmpty(), "expected a PATCH to /redfish/v1/Systems/1")

		var payload struct {
			Boot map[string]json.RawMessage `json:"Boot"`
		}
		Expect(json.Unmarshal(body, &payload)).To(Succeed())
		Expect(payload.Boot).To(HaveKey("BootSourceOverrideEnabled"))
		Expect(payload.Boot).To(HaveKey("BootSourceOverrideTarget"))
		Expect(payload.Boot).NotTo(HaveKey("BootSourceOverrideMode"),
			"BootSourceOverrideMode must not be sent on BMCs that don't advertise it — regression guard for #982")

		var typed struct {
			Boot schemas.Boot `json:"Boot"`
		}
		Expect(json.Unmarshal(body, &typed)).To(Succeed())
		Expect(typed.Boot.BootSourceOverrideEnabled).To(Equal(schemas.OnceBootSourceOverrideEnabled))
		Expect(typed.Boot.BootSourceOverrideTarget).To(Equal(schemas.PxeBootSource))
	})

	It("should include BootSourceOverrideMode=UEFI when the BMC advertises it", func(ctx SpecContext) {
		mux, patched, mu := supermicroSystemMux(true)
		server := httptest.NewServer(mux)
		defer server.Close()

		bmc := newTestSupermicroBMC(server)
		Expect(bmc.SetBootOverride(ctx, systemURI)).To(Succeed())

		mu.Lock()
		body := append(json.RawMessage(nil), *patched...)
		mu.Unlock()
		Expect(body).NotTo(BeEmpty(), "expected a PATCH to /redfish/v1/Systems/1")

		var typed struct {
			Boot schemas.Boot `json:"Boot"`
		}
		Expect(json.Unmarshal(body, &typed)).To(Succeed())
		Expect(typed.Boot.BootSourceOverrideMode).To(Equal(schemas.UEFIBootSourceOverrideMode))
		Expect(typed.Boot.BootSourceOverrideEnabled).To(Equal(schemas.OnceBootSourceOverrideEnabled))
		Expect(typed.Boot.BootSourceOverrideTarget).To(Equal(schemas.PxeBootSource))
	})
})

var _ = Describe("Supermicro firmware upgrade", func() {
	var smc *SupermicroRedfishBMC

	BeforeEach(func() {
		smc = &SupermicroRedfishBMC{}
	})

	Describe("supermicroBuildRequestBody", func() {
		It("should propagate update parameters but omit ForceUpdate", func() {
			params := &schemas.UpdateServiceSimpleUpdateParameters{
				ImageURI:    "http://example.com/firmware.bin",
				Username:    "admin",
				Password:    "password",
				ForceUpdate: true, // must be dropped — Supermicro rejects this property
				Targets:     []string{"/redfish/v1/Managers/1"},
			}

			body := smc.supermicroBuildRequestBody(params)

			Expect(body.ImageURI).To(Equal(params.ImageURI))
			Expect(body.Username).To(Equal(params.Username))
			Expect(body.Password).To(Equal(params.Password))
			Expect(body.Targets).To(Equal(params.Targets))
			// ForceUpdate must never be sent — Supermicro returns PropertyUnknown for it.
			Expect(body.ForceUpdate).To(BeFalse())
			// Supermicro does not require an OEM apply-time override.
			Expect(body.RedfishOperationApplyTime).To(BeEmpty())
		})
	})

	Describe("supermicroExtractTaskMonitorURI", func() {
		It("should extract URI from the Location header", func() {
			resp := &http.Response{
				Header: make(http.Header),
				Body:   io.NopCloser(strings.NewReader("")),
			}
			resp.Header.Set("Location", "/redfish/v1/TaskService/Tasks/1")

			uri, err := smc.supermicroExtractTaskMonitorURI(resp)
			Expect(err).NotTo(HaveOccurred())
			Expect(uri).To(Equal("/redfish/v1/TaskService/Tasks/1"))
		})

		It("should fall back to @odata.id in the response body", func() {
			resp := &http.Response{
				Header: make(http.Header),
				Body:   io.NopCloser(strings.NewReader(`{"@odata.id": "/redfish/v1/TaskService/Tasks/2"}`)),
			}

			uri, err := smc.supermicroExtractTaskMonitorURI(resp)
			Expect(err).NotTo(HaveOccurred())
			Expect(uri).To(Equal("/redfish/v1/TaskService/Tasks/2"))
		})

		It("should return an error when no URI is found", func() {
			resp := &http.Response{
				Header: make(http.Header),
				Body:   io.NopCloser(strings.NewReader("{}")),
			}

			_, err := smc.supermicroExtractTaskMonitorURI(resp)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unable to extract task monitor URI"))
		})
	})
})

var _ = Describe("Supermicro ensureTargets", func() {
	// Supermicro's SimpleUpdate requires Targets. When the caller omits them,
	// ensureTargets resolves a default: the Manager URI for BMC updates and the
	// ComputerSystem URI for BIOS updates.
	var smc *SupermicroRedfishBMC
	BeforeEach(func() {
		smc = &SupermicroRedfishBMC{}
	})

	// supermicroTargetsMux serves a service root linking both Managers and
	// Systems, a single Manager (BMC1) and a single ComputerSystem (1).
	supermicroTargetsMux := func() *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc("/redfish/v1/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			root := map[string]any{
				"@odata.id":      "/redfish/v1/",
				"Id":             "ServiceRoot",
				"RedfishVersion": "1.0.0",
				"Managers":       map[string]string{"@odata.id": "/redfish/v1/Managers"},
				"Systems":        map[string]string{"@odata.id": "/redfish/v1/Systems"},
			}
			_ = json.NewEncoder(w).Encode(root)
		})
		mux.HandleFunc("/redfish/v1/Managers", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(managersCollectionJSON([]string{"/redfish/v1/Managers/BMC1"}))
		})
		mux.HandleFunc("/redfish/v1/Managers/BMC1", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			m := map[string]any{
				"@odata.id": "/redfish/v1/Managers/BMC1",
				"Id":        "BMC1",
				"Name":      "BMC",
			}
			_ = json.NewEncoder(w).Encode(m)
		})
		mux.HandleFunc("/redfish/v1/Systems", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id": "/redfish/v1/Systems",
				"Members":   []map[string]string{{"@odata.id": "/redfish/v1/Systems/1"}},
			})
		})
		mux.HandleFunc("/redfish/v1/Systems/1", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// GetSystems skips systems without a BootSourceOverrideTarget, so include one.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id": "/redfish/v1/Systems/1",
				"Id":        "1",
				"Name":      "System 1",
				"Boot":      map[string]string{"BootSourceOverrideTarget": "None"},
			})
		})
		return mux
	}

	It("resolves the Manager URI for BMC updates when Targets is empty", func(ctx SpecContext) {
		server := httptest.NewServer(supermicroTargetsMux())
		DeferCleanup(server.Close)
		smc.RedfishBaseBMC = newTestRedfishBMC(server)

		params := &schemas.UpdateServiceSimpleUpdateParameters{ImageURI: "http://example.com/bmc.bin"}
		Expect(smc.ensureTargets(ctx, params, "manager")).To(Succeed())
		Expect(params.Targets).To(Equal([]string{"/redfish/v1/Managers/BMC1"}))
	})

	It("resolves the ComputerSystem URI for BIOS updates when Targets is empty", func(ctx SpecContext) {
		server := httptest.NewServer(supermicroTargetsMux())
		DeferCleanup(server.Close)
		smc.RedfishBaseBMC = newTestRedfishBMC(server)

		params := &schemas.UpdateServiceSimpleUpdateParameters{ImageURI: "http://example.com/bios.bin"}
		Expect(smc.ensureTargets(ctx, params, "system")).To(Succeed())
		Expect(params.Targets).To(Equal([]string{"/redfish/v1/Systems/1"}))
	})

	It("leaves caller-provided Targets untouched", func(ctx SpecContext) {
		params := &schemas.UpdateServiceSimpleUpdateParameters{
			ImageURI: "http://example.com/bmc.bin",
			Targets:  []string{"/redfish/v1/Managers/custom"},
		}
		Expect(smc.ensureTargets(ctx, params, "manager")).To(Succeed())
		Expect(params.Targets).To(Equal([]string{"/redfish/v1/Managers/custom"}))
	})
})

var _ = Describe("Supermicro CheckBMCPendingComponentUpgrade", func() {
	// Mirrors the real SoftwareInventory layout reported by a Supermicro BMC:
	// active slots carry a version, empty slots report "Not Present", and the
	// Redfish "Staged" flag is never set. A pending upgrade is detected by a
	// populated "Staging_<component>" slot (Version != "Not Present").
	const (
		stagingBMCURI  = "/redfish/v1/UpdateService/FirmwareInventory/Staging_BMC"
		stagingBIOSURI = "/redfish/v1/UpdateService/FirmwareInventory/Staging_BIOS"
	)

	// fwEntry builds a SoftwareInventory member JSON object.
	fwEntry := func(id, name, version string) []byte {
		m := map[string]any{
			"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/" + id,
			"Id":        id,
			"Name":      name,
			"Version":   version,
			"Staged":    false, // Supermicro never sets this
			"Active":    false,
		}
		b, _ := json.Marshal(m)
		return b
	}

	// supermicroFWMux serves a Redfish tree with a configurable Staging_BMC
	// version, defaulting to "Not Present" (nothing staged).
	supermicroFWMux := func(stagingBMCVersion string) *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc("/redfish/v1/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			root := map[string]any{
				"@odata.id":      "/redfish/v1/",
				"Id":             "ServiceRoot",
				"RedfishVersion": "1.0.0",
				"UpdateService":  map[string]string{"@odata.id": "/redfish/v1/UpdateService"},
			}
			_ = json.NewEncoder(w).Encode(root)
		})
		mux.HandleFunc("/redfish/v1/UpdateService", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id":         "/redfish/v1/UpdateService",
				"Id":                "UpdateService",
				"FirmwareInventory": map[string]string{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory"},
			})
		})
		mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory",
				"Members": []map[string]string{
					{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/BMC"},
					{"@odata.id": stagingBMCURI},
				},
			})
		})
		mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory/BMC", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fwEntry("BMC", "BMC", "01.05.01.00"))
		})
		mux.HandleFunc(stagingBMCURI, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fwEntry("Staging_BMC", "BMC Staging", stagingBMCVersion))
		})
		return mux
	}

	// BIOS variant, since the BIOS collection path differs from BMC.
	supermicroBIOSFWMux := func(stagingBIOSVersion string) *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc("/redfish/v1/", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			root := map[string]any{
				"@odata.id":      "/redfish/v1/",
				"Id":             "ServiceRoot",
				"RedfishVersion": "1.0.0",
				"UpdateService":  map[string]string{"@odata.id": "/redfish/v1/UpdateService"},
			}
			_ = json.NewEncoder(w).Encode(root)
		})
		mux.HandleFunc("/redfish/v1/UpdateService", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id":         "/redfish/v1/UpdateService",
				"Id":                "UpdateService",
				"FirmwareInventory": map[string]string{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory"},
			})
		})
		mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory",
				"Members": []map[string]string{
					{"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/BIOS"},
					{"@odata.id": stagingBIOSURI},
				},
			})
		})
		mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory/BIOS", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fwEntry("BIOS", "BIOS", "1.4"))
		})
		mux.HandleFunc(stagingBIOSURI, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fwEntry("Staging_BIOS", "BIOS Staging", stagingBIOSVersion))
		})
		return mux
	}

	newConnectedSupermicro := func(mux *http.ServeMux) *SupermicroRedfishBMC {
		server := httptest.NewServer(mux)
		DeferCleanup(server.Close)
		base := newTestRedfishBMC(server)
		return &SupermicroRedfishBMC{RedfishBaseBMC: base}
	}

	It("reports no pending BMC upgrade when the staging slot is Not Present", func(ctx SpecContext) {
		bmc := newConnectedSupermicro(supermicroFWMux("Not Present"))
		pending, err := bmc.CheckBMCPendingComponentUpgrade(ctx, ComponentTypeBMC)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeFalse(), "no pending upgrade expected when Staging_BMC is Not Present")
	})

	It("detects a pending BMC upgrade when the staging slot holds a version", func(ctx SpecContext) {
		bmc := newConnectedSupermicro(supermicroFWMux("01.07.07.01"))
		pending, err := bmc.CheckBMCPendingComponentUpgrade(ctx, ComponentTypeBMC)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeTrue(), "pending upgrade expected when Staging_BMC holds a version")
	})

	It("reports no pending BIOS upgrade when the staging slot is Not Present", func(ctx SpecContext) {
		bmc := newConnectedSupermicro(supermicroBIOSFWMux("Not Present"))
		pending, err := bmc.CheckBMCPendingComponentUpgrade(ctx, ComponentTypeBIOS)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeFalse(), "no pending upgrade expected when Staging_BIOS is Not Present")
	})

	It("detects a pending BIOS upgrade when the staging slot holds a version", func(ctx SpecContext) {
		bmc := newConnectedSupermicro(supermicroBIOSFWMux("3.2"))
		pending, err := bmc.CheckBMCPendingComponentUpgrade(ctx, ComponentTypeBIOS)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeTrue(), "pending upgrade expected when Staging_BIOS holds a version")
	})
})
