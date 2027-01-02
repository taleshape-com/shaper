// SPDX-License-Identifier: MPL-2.0

import { RiAdminLine } from "@remixicon/react";
import { createFileRoute, redirect, useNavigate } from "@tanstack/react-router";
import type * as React from "react";
import { useEffect, useState } from "react";
import { MenuTrigger } from "../components/MenuTrigger";
import { MenuProvider } from "../components/providers/MenuProvider";
import { Button } from "../components/tremor/Button";
import { Input } from "../components/tremor/Input";
import { Label } from "../components/tremor/Label";
import { useQueryApi } from "../hooks/useQueryApi";
import { useToast } from "../hooks/useToast";
import { localStorageJwtKey, useAuth } from "../lib/auth";
import { getSystemConfig } from "../lib/system";

interface APIKeySummary {
  id: string;
  createdBy?: string;
}

export const Route = createFileRoute("/settings")({
  loader: () => {
    const config = getSystemConfig();
    if (config.ssoLoginUrl) {
      throw redirect({
        to: "/",
      });
    }
  },
  component: Settings,
});

function Settings() {
  const navigate = useNavigate();
  const { toast } = useToast();
  const queryApi = useQueryApi();
  const config = getSystemConfig();
  const { userName, userId, refreshUserName } = useAuth();
  const [ownedApiKeyCount, setOwnedApiKeyCount] = useState(0);

  useEffect(() => {
    if (!config.apiKeysEnabled || !userId) {
      return;
    }
    let cancelled = false;
    (queryApi("keys") as Promise<{ keys: APIKeySummary[] }>)
      .then((res) => {
        if (cancelled || !res?.keys) return;
        const actor = `user:${userId}`;
        setOwnedApiKeyCount(
          res.keys.filter((k) => k.createdBy === actor).length,
        );
      })
      .catch(() => {
        // Non-critical: leave checkbox hidden if key list cannot be fetched
      });
    return () => {
      cancelled = true;
    };
  }, [config.apiKeysEnabled, userId, queryApi]);

  useEffect(() => {
    if (!userName && !userId) {
      // Small delay to let AuthProvider initialize from localStorage
      const timer = setTimeout(() => {
        const jwt = localStorage.getItem(localStorageJwtKey);
        if (!jwt) {
          navigate({ to: "/", replace: true });
        }
      }, 500);
      return () => clearTimeout(timer);
    }
  }, [userName, userId, navigate]);

  const handleUpdateName = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const form = e.currentTarget;
    const formData = new FormData(form);
    const rawName = formData.get("name");
    const newName = typeof rawName === "string" ? rawName.trim() : "";
    const MIN_NAME_LENGTH = 1;
    const MAX_NAME_LENGTH = 64;

    if (newName.length < MIN_NAME_LENGTH || newName.length > MAX_NAME_LENGTH) {
      toast({
        title: "Error",
        description: `Name must be between ${MIN_NAME_LENGTH} and ${MAX_NAME_LENGTH} characters.`,
        variant: "error",
      });
      return;
    }

    try {
      await queryApi(`users/${userId}/name`, {
        method: "POST",
        body: { name: newName },
      });

      await refreshUserName();

      toast({
        title: "Success",
        description: "Name updated successfully.",
      });
    } catch (error) {
      toast({
        title: "Error",
        description:
          error instanceof Error ? error.message : "Failed to update name",
        variant: "error",
      });
    }
  };

  const handleUpdatePassword = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const form = e.currentTarget;
    const formData = new FormData(form);
    const currentPassword = formData.get("currentPassword") as string;
    const newPassword = formData.get("newPassword") as string;
    const confirmPassword = formData.get("confirmPassword") as string;
    const revokeApiKeys = formData.get("revokeApiKeys") === "on";

    if (newPassword !== confirmPassword) {
      toast({
        title: "Error",
        description: "New passwords do not match",
        variant: "error",
      });
      return;
    }

    try {
      await queryApi(`users/${userId}/password`, {
        method: "POST",
        body: {
          currentPassword,
          newPassword,
          revokeApiKeys,
        },
      });

      await refreshUserName();
      if (revokeApiKeys) {
        setOwnedApiKeyCount(0);
      }

      toast({
        title: "Success",
        description: revokeApiKeys
          ? "Password updated and your API keys were revoked."
          : "Password updated successfully.",
      });

      // Clear the form
      form.reset();
    } catch (error) {
      toast({
        title: "Error",
        description:
          error instanceof Error ? error.message : "Failed to update password",
        variant: "error",
      });
    }
  };
  return (
    <MenuProvider isSettings>
      <title>User Settings</title>

      <div className="px-3 pb-3 min-h-dvh flex flex-col">
        <div className="flex">
          <MenuTrigger className="pr-1.5 py-3 -ml-1.5" />
          <h1 className="font-semibold font-display grow pb-4 pt-3.5">
            <RiAdminLine className="size-4 inline ml-1 mr-1 -mt-1" />
            User Settings
          </h1>
        </div>

        <div className="space-y-3 mt-2">
          <div className="bg-cbgs dark:bg-dbgs rounded-md shadow-sm p-6">
            <h2 className="text-lg font-semibold mb-4">Update Profile</h2>
            <form onSubmit={handleUpdateName} className="space-y-4 max-w-md">
              <div>
                <Label htmlFor="name">Name</Label>
                <Input
                  key={userName}
                  id="name"
                  name="name"
                  type="text"
                  defaultValue={userName}
                  required
                  className="mt-1"
                />
              </div>
              <Button type="submit">Update Name</Button>
            </form>
          </div>

          <div className="bg-cbgs dark:bg-dbgs rounded-md shadow-sm p-6">
            <h2 className="text-lg font-semibold mb-2">Change Password</h2>
            <p className="text-sm text-ctext2 dark:text-dtext2 mb-4 max-w-md">
              Changing your password signs out your other sessions.
            </p>
            <form
              onSubmit={handleUpdatePassword}
              className="space-y-4 max-w-md"
            >
              <div>
                <Label htmlFor="currentPassword">Current Password</Label>
                <Input
                  id="currentPassword"
                  name="currentPassword"
                  type="password"
                  required
                  className="mt-1"
                />
              </div>
              <div>
                <Label htmlFor="newPassword">New Password</Label>
                <Input
                  id="newPassword"
                  name="newPassword"
                  type="password"
                  required
                  minLength={8}
                  className="mt-1"
                />
              </div>
              <div>
                <Label htmlFor="confirmPassword">Confirm New Password</Label>
                <Input
                  id="confirmPassword"
                  name="confirmPassword"
                  type="password"
                  required
                  minLength={8}
                  className="mt-1"
                />
              </div>
              {ownedApiKeyCount > 0 && (
                <label className="flex items-start gap-2 cursor-pointer text-sm">
                  <input
                    type="checkbox"
                    name="revokeApiKeys"
                    defaultChecked={false}
                    className="mt-0.5 rounded-sm border-cb dark:border-db text-blue-600 focus:ring-blue-500"
                  />
                  <span>
                    Also revoke{" "}
                    {ownedApiKeyCount === 1
                      ? "the API key"
                      : `all ${ownedApiKeyCount} API keys`}{" "}
                    I created
                  </span>
                </label>
              )}
              <Button type="submit">Change Password</Button>
            </form>
          </div>
        </div>
      </div>
    </MenuProvider>
  );
}
