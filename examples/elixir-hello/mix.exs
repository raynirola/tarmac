defmodule ElixirHello.MixProject do
  use Mix.Project

  # No dependencies (so mix.lock is empty): OTP's :gen_tcp serves the page. A Plug or
  # Phoenix app works the same way, with its mix.lock committed.
  def project do
    [
      app: :elixir_hello,
      version: "0.1.0",
      elixir: "~> 1.15",
      start_permanent: Mix.env() == :prod,
      deps: [],
      releases: [elixir_hello: []]
    ]
  end

  def application do
    [extra_applications: [:logger], mod: {ElixirHello.Application, []}]
  end
end
