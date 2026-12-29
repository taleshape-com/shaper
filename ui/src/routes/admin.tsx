// SPDX-License-Identifier: MPL-2.0

import { createFileRoute, Link, Outlet, redirect, useLocation } from "@tanstack/react-router";
import { Helmet } from "react-helmet";
import { Tabs, TabsList, TabsTrigger } from "../components/tremor/Tabs";
import { MenuProvider } from "../components/providers/MenuProvider";
import { MenuTrigger } from "../components/MenuTrigger";
import { RiSettings4Line } from "@remixicon/react";
import { useQueryApi } from "../hooks/useQueryApi";
import { useEffect, useState } from "react";
import { getSystemConfig } from "../lib/system";
import { NatsDeprecationBanner } from "../components/NatsDeprecationBanner";

export const Route = createFileRoute("/admin")({
  loader: () => {
    const config = getSystemConfig();
    if (config.ssoLoginUrl && !config.apiKeysEnabled && config.jwtSecretStatic) {
      throw redirect({
        to: "/",
      });
    }
  },
  component: Admin,
});

function Admin () {
  const location = useLocation();
  const queryApi = useQueryApi();
  const [version, setVersion] = useState<string | null>(null);
  const [natsDeprecated, setNatsDeprecated] = useState(false);

  const config = getSystemConfig();
  const showUsersTab = !config.ssoLoginUrl;
  const showKeysTab = config.apiKeysEnabled;
  const showSecurityTab = !config.jwtSecretStatic;

  let selectedTab = "users";
  if (!showUsersTab) {
    selectedTab = showKeysTab ? "keys" : "security";
  }
  if (location.pathname.endsWith("/admin/keys")) {
    selectedTab = "keys";
  } else if (location.pathname.endsWith("/admin/security")) {
    selectedTab = "security";
  }

  useEffect(() => {
    const fetchVersion = async () => {
      try {
        const data = await queryApi("version") as {
          version: string;
          natsDeprecated?: boolean;
        };
        setVersion(data.version);
        setNatsDeprecated(Boolean(data.natsDeprecated));
      } catch (error) {
        // Silently fail - version is not critical
        console.error("Failed to fetch version:", error);
      }
    };
    fetchVersion();
  }, [queryApi]);

  return (
    <MenuProvider isAdmin>
      <Helmet>
        <title>Admin Settings</title>
        <meta name="description" content="Admin Settings" />
      </Helmet>

      <div className="px-3 pb-2 min-h-dvh flex flex-col">
        <div className="flex">
          <MenuTrigger className="pr-1.5 py-3 -ml-1.5" />
          <h1 className="font-semibold font-display flex-grow pb-4 pt-3.5">
            <RiSettings4Line className="size-4 inline ml-1 mr-1 -mt-1" />
            Admin Settings
          </h1>
        </div>

        <NatsDeprecationBanner natsDeprecated={natsDeprecated} className="mt-2" />

        <div className="bg-cbgs dark:bg-dbgs rounded-md shadow flex-grow flex flex-col mt-2">
          <div className="px-6 pt-6">
            <Tabs value={selectedTab} className="w-full">
              <TabsList>
                {showUsersTab && (
                  <TabsTrigger value="users" asChild>
                    <Link to="/admin">Users</Link>
                  </TabsTrigger>
                )}
                {showKeysTab && (
                  <TabsTrigger value="keys" asChild>
                    <Link to="/admin/keys">API Keys</Link>
                  </TabsTrigger>
                )}
                {showSecurityTab && (
                  <TabsTrigger value="security" asChild>
                    <Link to="/admin/security">Security</Link>
                  </TabsTrigger>
                )}
              </TabsList>
            </Tabs>
          </div>

          <div className="p-6 flex-grow">
            <Outlet />
          </div>
        </div>

        {version && (
          <div className="text-right mt-3 text-sm text-ctext/60 dark:text-dtext/60">
            <a
              href={version === "dev"
                ? "https://github.com/taleshape-com/shaper"
                : `https://github.com/taleshape-com/shaper/releases/tag/v${version}`
              }
              className="hover:underline"
              target="shaper-version"
            >Shaper {version === "dev" ? "dev" : `v${version}`}</a>
          </div>
        )}
      </div>
    </MenuProvider>
  );
}
