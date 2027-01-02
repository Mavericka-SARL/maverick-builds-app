/** A method's version as the catalogue writes it
 *  ("lightgbm==4.7.0;mlforecast==1.1.0+adapter.1"), as people read it:
 *  "lightgbm 4.7.0, mlforecast 1.1.0 · adapter 1". */
export function versionText(v: string | undefined): string {
  if (!v) return "";
  const [packages, adapter] = v.split("+adapter.");
  const text = packages.split(";").map(p => p.replace("==", " ")).join(", ");
  return adapter ? `${text} · adapter ${adapter}` : text;
}
