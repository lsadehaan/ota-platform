// The path the console is served under. A production build uses the placeholder below
// as its base path (next.config.js); the engine replaces it in every file it serves:
// with nothing when the console is opened directly, with "/p/<instance>" behind the
// IDNTEQ console's proxy. One build works under any prefix.
export const BASE: string = process.env.NODE_ENV === "production" ? "/__ota_base__" : ""
