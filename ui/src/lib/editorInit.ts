// SPDX-License-Identifier: MPL-2.0

import { loader } from "@monaco-editor/react";
import * as monaco from "monaco-editor/editor";
import "monaco-editor/features/register.all";
import "monaco-editor/languages/definitions/sql/register";

import editorWorker from "monaco-editor/editor/editor.worker?worker";

// Initialize Monaco Editor from source files instead of CDN
self.MonacoEnvironment = {
  getWorker () {
    return new editorWorker();
  },
};
loader.config({ monaco });
loader.init();
