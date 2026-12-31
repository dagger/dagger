import { func, object } from "../../../../decorators.js"

@object()
export class LockedListDefault {
  @func({ cache: "lock" })
  plan(versions: string[] = ["3.21", String(3.22)]): string {
    return versions.join(" ")
  }
}
