// SPDX-License-Identifier: MPL-2.0

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import {
  loadSystemConfig,
  getSystemConfig,
  localStorageSystemConfigKey,
} from "./system";

describe("system config", () => {
  const storage = new Map<string, string>();

  beforeEach(() => {
    storage.clear();
    vi.stubGlobal("window", {
      shaper: { defaultBaseUrl: "/" },
      location: { reload: vi.fn() },
    });
    vi.stubGlobal("localStorage", {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, val: string) => {
        storage.set(key, val);
      },
      removeItem: (key: string) => {
        storage.delete(key);
      },
      clear: () => {
        storage.clear();
      },
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("fetches fresh config when cached localStorage config is missing customSqlEnabled", async () => {
    // Simulate a pre-upgrade cached config without customSqlEnabled
    storage.set(
      localStorageSystemConfigKey,
      JSON.stringify({
        loginRequired: false,
        tasksEnabled: true,
        editEnabled: false,
        apiKeysEnabled: true,
        ingestEnabled: true,
        publicSharingEnabled: true,
        passwordProtectedSharingEnabled: true,
      }),
    );

    const freshConfig = {
      loginRequired: false,
      tasksEnabled: true,
      editEnabled: false,
      customSqlEnabled: true,
      apiKeysEnabled: true,
      ingestEnabled: true,
      publicSharingEnabled: true,
      passwordProtectedSharingEnabled: true,
    };

    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => freshConfig,
    });
    vi.stubGlobal("fetch", fetchMock);

    await loadSystemConfig();

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(getSystemConfig().customSqlEnabled).toBe(true);
    expect(window.location.reload).not.toHaveBeenCalled();
  });

  it("reloads when natsDeprecated changes after migrating off NATS", async () => {
    storage.set(
      localStorageSystemConfigKey,
      JSON.stringify({
        loginRequired: false,
        tasksEnabled: true,
        editEnabled: true,
        customSqlEnabled: true,
        apiKeysEnabled: true,
        ingestEnabled: true,
        publicSharingEnabled: true,
        passwordProtectedSharingEnabled: true,
        natsDeprecated: true,
      }),
    );

    const migratedConfig = {
      loginRequired: false,
      tasksEnabled: true,
      editEnabled: true,
      customSqlEnabled: true,
      apiKeysEnabled: true,
      ingestEnabled: true,
      publicSharingEnabled: true,
      passwordProtectedSharingEnabled: true,
      natsDeprecated: false,
    };

    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => migratedConfig,
    });
    vi.stubGlobal("fetch", fetchMock);

    await loadSystemConfig();
    await vi.waitFor(() => {
      expect(window.location.reload).toHaveBeenCalledTimes(1);
    });
    expect(getSystemConfig().natsDeprecated).toBe(false);
  });
});
