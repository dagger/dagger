import { func, object } from "../../../../decorators.js"

const release = "3.21"

@object()
export class LockedDefault {
  @func({ cache: "lock" })
  plan(packages: string[] = ["curl"], branch: string = `v${release}`): string {
    return `${branch}: ${packages.join(" ")}`
  }
}
