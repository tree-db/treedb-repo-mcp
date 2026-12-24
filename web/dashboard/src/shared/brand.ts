// Typed TreeDB.ai brand helpers consuming synced internal/dashboard/site/brand.html.
import brandHtml from '../../../../internal/dashboard/site/brand.html?raw';

export const BRAND_HTML: string = brandHtml.trim();
export const BRAND_TEMPLATE_ID = 'brandTemplate';
export const BRAND_HOME_URL = 'https://treedb.ai/';
export const BRAND_ARIA_LABEL = 'TreeDB.ai home';

/**
 * Clones the server-injected TreeDB.ai brand template (<template id="brandTemplate">)
 * via safe DOM node cloning.
 */
export function cloneBrandTemplate(doc: Document = document): DocumentFragment | null {
  const tpl = doc.getElementById(BRAND_TEMPLATE_ID) as HTMLTemplateElement | null;
  if (!tpl?.content?.firstElementChild) return null;
  return tpl.content.cloneNode(true) as DocumentFragment;
}
