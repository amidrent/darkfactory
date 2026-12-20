import { defineConfig } from "@playwright/test";
import { randomBytes } from "node:crypto";
const primaryKey = process.env.DF_TEST_KEY?.trim();
const legacyKey = process.env.DF3_TEST_KEY?.trim();
if (primaryKey && legacyKey && primaryKey !== legacyKey) {
  throw new Error("conflicting DF_TEST_KEY and DF3_TEST_KEY");
}
const key = primaryKey || legacyKey || randomBytes(32).toString("hex");
process.env.DF_TEST_KEY = key;
export default defineConfig({
  testDir: "e2e",
  workers: 1,
  use: {
    baseURL: "http://127.0.0.1:17313",
    browserName: "chromium",
    launchOptions: { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH },
  },
  webServer: {
    command: "../bin/dfc serve --demo --write --addr 127.0.0.1:17313",
    url: "http://127.0.0.1:17313/",
    env: { DF_OWNER_KEY: key, DF3_OWNER_KEY: "" },
  },
});
