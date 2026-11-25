import { render } from "preact";
import { initTheme } from "./theme";
import { App } from "./views/App";
import "./style.css";

initTheme();
render(<App />, document.getElementById("app")!);
