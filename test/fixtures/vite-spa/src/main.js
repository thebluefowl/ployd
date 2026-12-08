// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

/* global document */
import "./style.css";
import { message } from "./message.js";

document.querySelector("#app").textContent = message;
