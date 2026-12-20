# Restore mod settings and files

## Room settings

Open **Room Mods → History & presets**.

- **Changes** shows the settings saved before a panel edit. Pick a change, click **Preview restore**, and select the worlds you want to restore. The complete mod configuration for each selected world will be replaced, including any subsequent edits. Leave other worlds unselected to keep their current settings.
- **Mod presets** lets you save the current mod list, switches and options of all worlds. Open the same tab in another room and choose the source settings for each target world. Deleting a preset leaves previously applied settings in place.
- A successful restart record comes from a confirmed restart after a room mod update. Ordinary starts do not scan or copy files. A successful start alone cannot establish that every mod loaded correctly. If needed, [reproduce a problem on a copy](mod-diagnostics.en.md#check-mod-conflicts-on-a-copy).

Restoring settings leaves player saves and running worlds untouched. Check for missing files and restart the affected worlds when ready. To also restore files, use a verified restart record with all required versions available. Check the other rooms using the same installation before confirming.

If a version or the affected rooms change after preview, review a fresh preview. A multi-file or multi-machine restore can finish only partly. If interrupted, inspect each installation and world before continuing.

History begins when the feature is installed. The panel does not monitor manual edits. The database contains the original configuration, which may include private mod settings. Protect database backups and review any settings you share. Each entry covers at most 64 worlds and 16 MiB of configuration. Automatic history retains up to 30 entries or 32 MiB per room, with preference for one additional confirmed restart, under a global limit of 512 entries and 128 MiB. Shared presets are capped at 30 entries and 64 MiB. Remove unused presets when full.

## Mod files

Select the machine and installation in the mod inventory. Use **Upload local mod** to install a trusted ZIP or **Versions** to replace a local mod or restore a retained version. New mods must also be enabled under Room Mods. For rooms spanning several machines, install files on each relevant installation. Remote machines need an Agent with `runtime.mods.versions.v1`.

Use one ZIP up to 64 MiB, containing up to 256 MiB expanded and 10,000 files and directories. Include a nonempty `modinfo.lua` at the archive root or in its only top-level folder. Links, encrypted files, unsafe paths and duplicate names are rejected. **Only install trusted code.** DST executes it when loading the mod. Replacement swaps the entire directory. Back up any private files stored inside it first.

Each local or Workshop file root retains up to three versions per mod under a shared budget of 128 versions and 1 GiB. Workshop downloads can continue even if older files cannot be retained. Old Workshop versions may be incompatible with clients, and future updates can replace them. Back up important saves separately.

Through MCP, a panel administrator with global access can discover history, preview changes, and manage presets and retained versions. ZIP uploads require a signed-in panel session. See the [OpenAPI contract](openapi-v2.yaml) for request fields.
