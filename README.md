# pulumi-language-blood

Write [Pulumi](https://www.pulumi.com) programs in [Blood](https://github.com/anomalyco/blood).

```blood
namespace app

fn program() needs { pulumi.Engine } fails { pulumi.Error } {
    let length: pulumi.Output<i64> = pulumi.config_or("length", "number", pulumi.integer(2))?.cast()
    let pet = pulumi_random.RandomPet.new("pet", .{ length: .Some(length) }, .{})?
    pulumi.export("name", pet.id)
}

pub fn main() -> u8 {
    provide { std.sys.Host, std.tasks.PoolTasks } {
        let settings = pulumi.settings()
        provide { pulumi.Live(settings) } { pulumi.run({ => try program() }) }
    }
}
```

This is experimental. Blood itself is pre-alpha, and this is built and tested against Blood 0.0.22 and Pulumi 3.283.0. A newer Blood may not compile it.

## Install

You need Go, [Blood](https://github.com/anomalyco/blood#readme), git and the [Pulumi CLI](https://www.pulumi.com/docs/install/). Put the language host on your `PATH`, where the CLI looks for it:

```sh
go install github.com/pierskarsenbarg/pulumi-language-blood/cmd/pulumi-language-blood@latest
```

## Try it

[`examples/hello`](examples/hello) doesn't need a cloud account:

```sh
cd examples/hello
pulumi install
pulumi stack init dev
pulumi up
```

To start your own project, copy that folder without its `pulumi-sdks.json`. `pulumi install` then fetches the `pulumi` package from this repository. Add a provider with:

```sh
pulumi package add random
```

That writes a Blood SDK to `sdks/random`, which you should commit. Blood checks the whole of an SDK the first time, then only what changed. For the AWS SDK, which is a million lines, the first check took about 27 seconds on 4 cores and a preview after an edit took 3.

`pulumi convert --from pcl --language blood` turns a PCL program into a Blood one. Other source languages go through the same generator, but only PCL has been tried.

## Writing programs

| To | Write |
| --- | --- |
| Create a resource | `pulumi_random.RandomPet.new("name", .{ length: .Some(pulumi.integer(2)) }, .{})?` |
| Set options | `.{ protect: .Some(true), depends_on: [other.out().any()], parent: .Some(group.clone()) }` |
| Make an output | `pulumi.text("x")`, `pulumi.integer(1)`, `pulumi.boolean(true)`, `pulumi.list<str>([..])`, `pulumi.object([("key", ..)])` |
| Change an output | `out.map({ (s: str) -> str => "$s!" })` |
| Join outputs into text | `pulumi.interpolate([pulumi.text("pet-").any(), pet.id.any()])` |
| Mark an output secret | `out.secret()` |
| Read configuration | `pulumi.config("name", "string")?`, `pulumi.config_or(..)`, `pulumi.config_secret(..)` |
| Export a stack output | `pulumi.export("name", out)` |
| Group resources | `pulumi.component("app:index:Thing", "name", [], .{})?`, then `group.finish([..])?` |
| Read another stack | `pulumi.StackReference` and `pulumi.stack_output` |
| Run a command around a resource's changes | `pulumi.Hook.resource(..)?` and the `hooks` option |

Names from a provider become `snake_case` fields and `PascalCase` types. One that's a Blood keyword gets a `_` at the end, such as `region_`, and one over 120 characters is cut short and ends in a hash.

An `Output` already holds its value when you get it, because registering a resource waits for the engine to finish with it. In a preview the value can be unknown, and `map` then doesn't call your function. Outputs still carry their dependencies and secrecy, so use `map` and the functions above instead of taking a value out with `peek`.

A failed registration returns a `pulumi.Error`. With `?` it ends the program and the update fails.

## What doesn't work

- **Resources are created one at a time, unless you use `fork`.** Each registration waits for the one before it, so a large stack deploys more slowly than in other languages. See below.
- **Messages over about 4 MB can't be sent.** Blood's `grpc` package can't send more than 4,259,840 bytes in one message, so a resource with larger inputs fails.
- **Hooks only run commands, one at a time.** They can't call a Blood function.
- **Components can't refer to each other in a cycle.**
- **Text must be UTF-8.** Blood's `str` can't hold other bytes.
- **Errors don't give the line that registered the resource.**
- **Providers, multi-language components and policy packs can't be written in Blood**, though programs can use those written in other languages.
- **Debugging and `--tracing` aren't supported.**

### Creating resources in parallel

Register them from tasks. `program` also `needs { std.tasks.Tasks }`:

```blood
scope {
    let a = fork { pulumi_random.RandomPet.new("a", .{}, .{})? }
    let b = fork { pulumi_random.RandomPet.new("b", .{}, .{})? }
    // Join every task before using `?`: Blood doesn't let you leave one unjoined.
    let one = std.tasks.Task.join(move a)
    let two = std.tasks.Task.join(move b)
    pulumi.export("a", one?.id)
    pulumi.export("b", two?.id)
}
```

## Develop

| Folder | Contents |
| --- | --- |
| `sdk/pulumi` | The `pulumi` package that programs use |
| `sdk/pulumi/proto` | gRPC bindings, written by `scripts/generate-protos.sh` |
| `internal/codegen` | Generators for provider SDKs, programs and projects |
| `internal/host` | The language host that the CLI talks to |
| `tests` | Pulumi's conformance tests for languages |

```sh
(cd sdk && blood pkg fetch && blood check)   # check the pulumi package
go test ./internal/...              # quick tests of the generators
go test ./tests -timeout 80m        # every conformance test, about 20 minutes on 4 cores
go test ./tests -run 'TestConformance/l1-'
PULUMI_ACCEPT=1 go test ./tests     # rewrite the generated code in tests/testdata
```

Blood passes 200 of Pulumi's 224 language conformance tests. The other 24 are skipped: 19 are for providers and policy packs, and [`tests/unsupported_test.go`](tests/unsupported_test.go) says why for the other five.

The version of the `pulumi` package is in `sdk/pulumi/package.blood` and `internal/codegen/project.go`. To release one, change both and push the tag `sdk/v<version>`, which is what `pulumi install` fetches.
