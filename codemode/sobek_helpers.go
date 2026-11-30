package codemode

import (
	"encoding/json"
	"fmt"

	"codex_go/tool"
	"github.com/grafana/sobek"
)

func installSobekHelpers(runtime *sobek.Runtime, items *[]ContentItem, state *sobekExecutionState) error {
	if err := runtime.Set("text", func(call sobek.FunctionCall) sobek.Value {
		if !state.active() {
			return sobek.Undefined()
		}
		value := sobek.Undefined()
		if len(call.Arguments) > 0 {
			value = call.Argument(0)
		}
		text, ok := renderSobekText(value, state)
		if !ok {
			return sobek.Undefined()
		}
		state.appendOutput(items, InputText(text))
		return sobek.Undefined()
	}); err != nil {
		return fmt.Errorf("install text helper: %w", err)
	}
	if err := runtime.Set("audio", func(call sobek.FunctionCall) sobek.Value {
		if !state.active() {
			return sobek.Undefined()
		}
		value := sobek.Undefined()
		if len(call.Arguments) > 0 {
			value = call.Argument(0)
		}
		item, message := normalizeSobekAudio(value)
		if !state.active() {
			return sobek.Undefined()
		}
		if message != "" {
			// Sobek host functions report JavaScript errors by panicking with
			// an Error object; the runtime converts it into a script exception.
			state.mu.Lock()
			defer state.mu.Unlock()
			if !state.active() {
				return sobek.Undefined()
			}
			panic(runtime.NewTypeError(message))
		}
		state.appendOutput(items, item)
		return sobek.Undefined()
	}); err != nil {
		return fmt.Errorf("install audio helper: %w", err)
	}
	if err := runtime.Set("content", func(call sobek.FunctionCall) sobek.Value {
		if !state.active() {
			return sobek.Undefined()
		}
		value := sobek.Undefined()
		if len(call.Arguments) > 0 {
			value = call.Argument(0)
		}
		item, message := normalizeSobekContent(value)
		if !state.active() {
			return sobek.Undefined()
		}
		if message != "" {
			state.mu.Lock()
			defer state.mu.Unlock()
			if !state.active() {
				return sobek.Undefined()
			}
			panic(runtime.NewTypeError(message))
		}
		state.appendOutput(items, item)
		return sobek.Undefined()
	}); err != nil {
		return fmt.Errorf("install content helper: %w", err)
	}
	if err := runtime.Set("exit", func() {
		state.exitRequested.Store(true)
		state.requestTermination(errEngineExit)
		runtime.Interrupt(errEngineExit)
	}); err != nil {
		return fmt.Errorf("install exit helper: %w", err)
	}
	if _, err := runtime.RunString(sobekSettledHelpers); err != nil {
		return fmt.Errorf("install settled helpers: %w", err)
	}
	if _, err := runtime.RunString(sobekContentHelpers); err != nil {
		return fmt.Errorf("install content helpers: %w", err)
	}
	return nil
}

// sobekSettledHelpers ports the runtime-owned settlement helpers introduced
// upstream in codex-rs/code-mode-runtime/src/runtime/settled.js (#51126).
//
// Upstream relies on an async generator consumed with `for await`; Sobek rejects
// both constructs at parse time ("Async generators are not supported yet") and
// does not expose Symbol.asyncIterator, so `as_settled` returns a hand-rolled
// single-consumer settlement stream whose `next()`/`return()` promise protocol
// reproduces the upstream generator exactly: each input is observed once, every
// settlement is queued in settlement order while the consumer is busy, records
// carry {index, status, value|reason} (Map inputs keep their keys), and an early
// `return()` drops the queued records.
const sobekSettledHelpers = `
(() => {
  function as_settled(promises) {
    let ready = [];
    let pending = 0;
    let waiters = [];
    let closed = false;

    function settle(result) {
      pending--;
      if (closed) return;
      ready.push(result);
      if (waiters.length > 0) {
        const resolvers = waiters;
        waiters = [];
        for (const resolve of resolvers) resolve();
      }
    }

    const keyed = promises instanceof Map;
    let position = 0;
    try {
      for (const entry of promises) {
        const [index, promise] = keyed ? entry : [position++, entry];
        pending++;
        Promise.resolve(promise).then(
          (value) => settle({ index, status: "fulfilled", value }),
          (reason) => settle({ index, status: "rejected", reason }),
        );
      }
    } catch (error) {
      closed = true;
      throw error;
    }

    function next() {
      if (ready.length > 0) {
        return Promise.resolve({ value: ready.shift(), done: false });
      }
      if (closed || pending === 0) {
        closed = true;
        return Promise.resolve({ value: undefined, done: true });
      }
      return new Promise((resolve) => {
        waiters.push(() => resolve(next()));
      });
    }

    return {
      next,
      return() {
        closed = true;
        ready = [];
        waiters = [];
        return Promise.resolve({ value: undefined, done: true });
      },
    };
  }

  async function stream_settled(promises, emit) {
    if (typeof emit !== "function") {
      throw new TypeError("stream_settled requires a callback");
    }
    const iterator = as_settled(promises);
    try {
      for (;;) {
        const step = await iterator.next();
        if (step.done) break;
        await emit(step.value);
      }
    } finally {
      iterator.return();
    }
  }

  Object.assign(globalThis, { as_settled, stream_settled });
})();
`

// dedupeMCPTextFallback delegates to the shared rule so the in-process and
// host code-mode engines print the same JSON (Rust #63540).
func dedupeMCPTextFallback(exported any) (any, bool) {
	return tool.DedupeMCPTextFallback(exported)
}

func renderSobekText(value sobek.Value, state *sobekExecutionState) (string, bool) {
	if !state.active() {
		return "", false
	}
	if sobek.IsUndefined(value) {
		return "undefined", true
	}
	if sobek.IsNull(value) {
		return "null", true
	}
	if _, ok := value.Export().(string); ok {
		return value.String(), state.active()
	}
	exported := value.Export()
	if !state.active() {
		return "", false
	}
	if state.mcpResultDedup {
		// Rust #63540 consults the value's private marker first: an MCP-shaped
		// object the script built is ordinary JSON and prints in full.
		if object, marked := value.(*sobek.Object); marked && state.markedMCPResult(object) {
			if deduped, ok := dedupeMCPTextFallback(exported); ok {
				exported = deduped
			}
		}
	}
	encoded, err := json.Marshal(exported)
	if err == nil {
		return string(encoded), state.active()
	}
	return value.String(), state.active()
}
