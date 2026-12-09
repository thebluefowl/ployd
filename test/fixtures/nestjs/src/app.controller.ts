// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { Controller, Get } from "@nestjs/common";
import { marker } from "./marker";

@Controller()
export class AppController {
  @Get()
  index() {
    return { message: "Hello from the Ployd nestjs fixture", marker };
  }

  @Get("health")
  health() {
    return { ok: true };
  }
}
