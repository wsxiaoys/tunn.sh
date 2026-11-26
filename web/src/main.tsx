import { render } from "preact";
import { initDebug } from "./debug";
import { App } from "./views/App";
import "./style.css";

initDebug();
render(<App />, document.getElementById("app")!);
