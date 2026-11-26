import { render } from "preact";
import { initDebug } from "./debug";
import { initTheme } from "./theme";
import { App } from "./views/App";
import "./style.css";

initTheme();
initDebug();
render(<App />, document.getElementById("app")!);
