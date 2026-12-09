// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { marker } from "./marker.js";

// Every generated component (src/generated, about 50k lines, written by
// test/fixtures/gen) is rendered, so none is tree-shaken away. Without them
// the seed still builds.
const widgets = Object.values(import.meta.glob("./generated/*.jsx", { eager: true, import: "default" }));

export default function App() {
  return (
    <main>
      <h1>Hello from the Ployd vite-react-50k fixture</h1>
      <p>{marker}</p>
      {widgets.map((W, i) => (
        <W key={i} />
      ))}
    </main>
  );
}
