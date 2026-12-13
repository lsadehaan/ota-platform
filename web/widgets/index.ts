// /ui/widgets.js: the OTA platform's custom elements (integration contract,
// section 3), for its own pages and for other apps. Load it as a module from
// the engine, or through a proxy in front of it:
//
//   <script type="module" src="/ui/widgets.js"></script>
//   <idnteq-ota-campaign-overview></idnteq-ota-campaign-overview>
//   <idnteq-ota-campaign-globe></idnteq-ota-campaign-globe>
//
// See docs/campaign-globe.md for the attributes, events and the API they use.

export { CampaignGlobe } from "./campaign-globe"
export { CampaignOverview } from "./campaign-overview"
