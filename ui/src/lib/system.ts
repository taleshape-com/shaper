// SPDX-License-Identifier: MPL-2.0

import { localStorageJwtKey, localStorageTokenKey } from "./auth";

export interface ISystemConfig {
  loginRequired: boolean;
  tasksEnabled: boolean;
  editEnabled: boolean;
  customSqlEnabled: boolean;
  apiKeysEnabled: boolean;
  ingestEnabled: boolean;
  publicSharingEnabled: boolean;
  passwordProtectedSharingEnabled: boolean;
  ssoLoginUrl?: string;
  jwtSecretStatic?: boolean;
  typeTagSyntaxEnabled: boolean;
}

export const localStorageSystemConfigKey = "shaper-system-config";

let systemConfig: ISystemConfig | null = null;

const isValidSystemConfig = (data: unknown): data is ISystemConfig => {
  if (typeof data !== "object" || data === null) {
    return false;
  }
  const c = data as Record<string, unknown>;
  return (
    typeof c.loginRequired === "boolean" &&
    typeof c.tasksEnabled === "boolean" &&
    typeof c.editEnabled === "boolean" &&
    typeof c.customSqlEnabled === "boolean" &&
    typeof c.apiKeysEnabled === "boolean" &&
    typeof c.ingestEnabled === "boolean" &&
    typeof c.publicSharingEnabled === "boolean" &&
    typeof c.passwordProtectedSharingEnabled === "boolean" &&
    typeof c.typeTagSyntaxEnabled === "boolean"
  );
};

const configFromLocalStorage = () => {
  const storedVal = localStorage.getItem(localStorageSystemConfigKey);
  if (storedVal) {
    try {
      const parsed: unknown = JSON.parse(storedVal);
      if (!isValidSystemConfig(parsed)) {
        console.warn("Invalid or outdated system config format in localStorage");
        return false;
      }
      systemConfig = parsed;
      return true;
    } catch (e) {
      console.warn("Invalid JSON in localStorage for system config", e);
    }
  }
  return false;
};

export const fetchSystemConfig = async () => {
  const response = await fetch(`${window.shaper.defaultBaseUrl}api/system/config`);
  if (!response.ok) {
    throw new Error("Failed to fetch system config");
  }
  const data = await response.json() as ISystemConfig;
  if (typeof data !== "object" || data === null) {
    throw new Error("Invalid system config format");
  }
  systemConfig = data;
  localStorage.setItem(localStorageSystemConfigKey, JSON.stringify(data));
  if (!data.loginRequired || data.ssoLoginUrl) {
    localStorage.removeItem(localStorageTokenKey);
  }
};

const configChanged = (existingSystemConfig: ISystemConfig) => {
  const refreshedSystemConfig = getSystemConfig();
  return existingSystemConfig.loginRequired !== refreshedSystemConfig.loginRequired ||
    existingSystemConfig.tasksEnabled !== refreshedSystemConfig.tasksEnabled ||
    existingSystemConfig.editEnabled !== refreshedSystemConfig.editEnabled ||
    existingSystemConfig.customSqlEnabled !== refreshedSystemConfig.customSqlEnabled ||
    existingSystemConfig.apiKeysEnabled !== refreshedSystemConfig.apiKeysEnabled ||
    existingSystemConfig.ingestEnabled !== refreshedSystemConfig.ingestEnabled ||
    existingSystemConfig.publicSharingEnabled !== refreshedSystemConfig.publicSharingEnabled ||
    existingSystemConfig.passwordProtectedSharingEnabled !== refreshedSystemConfig.passwordProtectedSharingEnabled ||
    existingSystemConfig.ssoLoginUrl !== refreshedSystemConfig.ssoLoginUrl ||
    existingSystemConfig.jwtSecretStatic !== refreshedSystemConfig.jwtSecretStatic ||
    existingSystemConfig.typeTagSyntaxEnabled !== refreshedSystemConfig.typeTagSyntaxEnabled;
};

export const reloadSystemConfig = async () => {
  const previousConfig = getSystemConfig();
  await fetchSystemConfig();
  if (configChanged(previousConfig)) {
    console.warn("System config has changed, reloading...");
    localStorage.removeItem(localStorageJwtKey);
    window.location.reload();
  }
};

export const loadSystemConfig = async () => {
  if (configFromLocalStorage()) {
    reloadSystemConfig();
    return;
  }
  await fetchSystemConfig();
};

export const getSystemConfig = (): ISystemConfig => {
  if (systemConfig === null) {
    throw new Error("System config not loaded");
  }
  return systemConfig;
};
