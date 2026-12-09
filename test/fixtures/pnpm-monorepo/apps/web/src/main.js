// SPDX-License-Identifier: AGPL-3.0-only
import { banner, marker } from "@fixture/ui";

const app = document.getElementById("app");
app.append(banner("Hello from the Ployd pnpm-monorepo fixture"));
const p = document.createElement("p");
p.textContent = marker;
app.append(p);
