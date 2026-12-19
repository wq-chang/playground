/// <reference types="vite/client" />

// oxlint-disable-next-line typescript/consistent-type-definitions
interface ImportMetaEnv {
  readonly VITE_REALM_URL: string;
  readonly VITE_REALM_NAME: string;
  readonly VITE_REALM_CLIENT_ID: string;
}

// oxlint-disable-next-line typescript/consistent-type-definitions
interface ImportMeta {
  readonly env: ImportMetaEnv;
}
