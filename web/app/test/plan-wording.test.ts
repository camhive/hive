import { describe, expect, it } from "vitest";
import de from "../src/i18n/de.json";
import en from "../src/i18n/en.json";

const texts = (v: unknown): string[] => (typeof v === "string" ? [v] : Object.values(v as object).flatMap(texts));

// ADR-0028: Free is the whole product. Nothing asks anyone to upgrade, and
// the retired plans are not named.
describe("plan wording", () => {
  for (const [lang, dict] of Object.entries({ en, de })) {
    it(`${lang} names no retired plan and asks for no upgrade`, () => {
      const bad = texts(dict).filter((s) => /\b(Plus|Pro)\b|upgrad|wechseln Sie den Tarif|paid plan|bezahlte Tarife/i.test(s.replace(/\bpro\b/g, "")));
      expect(bad).toEqual([]);
    });
  }
  // Elsewhere a text cannot know whether the reader is a supporter already, or
  // whether this build has a support link (components/PlanLimitBox.tsx does).
  it("names Supporter only in the texts shown with a support link", () => {
    for (const dict of [en, de]) {
      const { supporter: _s, supporterRaises: _r, ...plan } = dict.plan;
      expect(texts({ ...dict, plan }).filter((s) => /supporter/i.test(s))).toEqual([]);
    }
  });
  it("names no number of hives where someone registers", () => {
    expect(en.auth.registerIntro + de.auth.registerIntro).not.toMatch(/one hive|einen Hive/);
  });
});
