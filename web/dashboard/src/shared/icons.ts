// Typed TreeDB.ai SVG icon paths synced from tree-db/treedb-site packages/ui/icons.mjs.
import { ICON_PATHS } from '../../../../internal/dashboard/site/icons.mjs';

export { ICON_PATHS };
export type IconName = keyof typeof ICON_PATHS;
export const ICON_NAMES = Object.keys(ICON_PATHS) as readonly IconName[];

export function iconPath(name: IconName): string {
  return ICON_PATHS[name];
}
