// SPDX-License-Identifier: AGPL-3.0-only
export { marker } from "./marker.js";

export function banner(text) {
  const el = document.createElement("h1");
  el.textContent = text;
  return el;
}
