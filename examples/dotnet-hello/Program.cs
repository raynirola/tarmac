// A minimal ASP.NET app: answers on $PORT.
var builder = WebApplication.CreateBuilder(args);
var port = Environment.GetEnvironmentVariable("PORT") ?? "8080";
builder.WebHost.UseUrls($"http://0.0.0.0:{port}");

var app = builder.Build();
app.MapGet("/", () => Results.Content(
    $"<h1>Hello from .NET {Environment.Version}</h1><p>Deployed on tarmac.</p>", "text/html"));
app.Run();
