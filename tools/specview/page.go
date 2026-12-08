package main

const pageHTML = `<!doctype html>
<html lang="en" data-theme="paper">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · {{.AreaTitle}} · Specs</title>
<link rel="stylesheet" href="/assets/css/tokens.css">
<link rel="stylesheet" href="/assets/css/base.css">
<link rel="stylesheet" href="/assets/css/components.css">
<link rel="stylesheet" href="/assets/site.css">
</head>
<body>
<header class="bar">
  <a class="wordmark bar__brand" href="/" aria-label="Specs">` + markSVG + `centric</a>
  <span class="bar__what">Specs</span>
</header>

<div class="sp">
  <aside class="sp__nav" aria-label="Areas">
    {{range .Areas}}
      {{if .Active}}
      <div class="na na--on">
        <span class="na__t">{{.Title}}</span>
        <div class="na__pages">
          {{range .Pages}}{{if .Slug}}<a href="/{{$.Area}}/{{.Slug}}"{{if .Active}} aria-current="page"{{end}}>{{.Title}}</a>{{else}}<span class="soon">{{.Title}}</span>{{end}}{{end}}
        </div>
      </div>
      {{else if .Written}}<a class="na" href="/{{.Slug}}">{{.Title}}</a>
      {{else}}<span class="na soon">{{.Title}}</span>{{end}}
    {{end}}
  </aside>

  <main class="sp__main">
    <p class="eyebrow">{{.AreaTitle}}</p>
    <h1 class="sp__title">{{.Title}}</h1>
    {{if .Intro}}<div class="sp__statement">{{.Intro}}</div>{{end}}
    <div class="sp__state">
      {{if .Untested}}<span class="state state--warn">Some parts have no test yet</span>{{else}}<span class="state state--ok">Every part is tested</span>{{end}}
      {{if .Checked}}{{if .Drifted}}<span class="state state--err">A type differs from the code</span>{{else}}<span class="state state--ok">Types match the code</span>{{end}}{{end}}
    </div>

    {{range .Groups}}
    <section class="gr" id="{{.Anchor}}">
      {{if not .Shapes}}<h2 class="gr__t">{{.Title}}</h2>{{end}}
      {{if .Intro}}<div class="gr__intro md">{{.Intro}}</div>{{end}}

      {{range .Endpoints}}
      <article class="ep" id="{{.Anchor}}">
        <h3 class="ep__h"><span class="m m--{{lower .Method}}">{{.Method}}</span><code class="ep__path">{{.Path}}</code></h3>
        {{if .Summary}}<div class="ep__sum md">{{.Summary}}</div>{{end}}
        {{if .WhoMay}}<div class="who"><span class="lbl">Who may</span><span class="who__t">{{.WhoMay}}</span>{{template "mark" .WhoMayProof}}</div>{{end}}

        {{range .Takes}}
        <div class="part">
          <div class="part__h"><span class="lbl">{{.Label}}</span>{{if .Type}}<span class="tname">{{.Type}}</span>{{end}}{{template "drift" .Drift}}</div>
          {{template "fields" .Fields}}
        </div>
        {{end}}

        {{range .Answers}}
        <div class="part">
          <div class="part__h"><span class="lbl">Response</span><span class="status">{{.Status}}</span>{{if .Type}}{{if .Shared}}<a class="tname tname--link" href="/{{$.Area}}/types#{{lower .Type}}">{{.Type}}</a>{{else}}<span class="tname">{{.Type}}</span>{{end}}{{end}}{{template "drift" .Drift}}<span class="grow"></span>{{template "mark" .Proof}}</div>
          {{if .Shared}}<details class="more"><summary>Fields</summary>{{template "fields" .Fields}}</details>{{else if .Fields}}{{template "fields" .Fields}}{{else}}<p class="none">No body</p>{{end}}
        </div>
        {{end}}

        {{if .Errors}}
        <div class="part">
          <div class="part__h"><span class="lbl">Errors</span></div>
          <div class="rows">{{range .Errors}}<div class="err"><span class="status">{{.Status}}</span><code class="code">{{.Code}}</code><span class="when">{{.When}}</span>{{template "mark" .Proof}}</div>{{end}}</div>
        </div>
        {{end}}

        {{if .Behaviours}}
        <div class="part">
          <div class="part__h"><span class="lbl">Behaviour</span></div>
          <div class="rows">{{range .Behaviours}}{{template "behaviour" .}}{{end}}</div>
        </div>
        {{end}}

        {{if .Orphans}}
        <div class="orphans"><span class="lbl">Tests of nothing here</span>{{range .Orphans}}<code title="{{.Where}}">{{.Test}}</code>{{end}}</div>
        {{end}}
      </article>
      {{end}}

      {{if .Behaviours}}<div class="rows rows--page">{{range .Behaviours}}{{template "behaviour" .}}{{end}}</div>{{end}}

      {{range .Shapes}}
      <article class="shape" id="{{.Anchor}}">
        <div class="shape__h"><h2 class="shape__t">{{.Type}}</h2>{{template "drift" .Drift}}</div>
        {{if .UsedBy}}<div class="used"><span class="lbl">Used by</span>{{range .UsedBy}}<a href="/{{$.Area}}/api#{{.Anchor}}"><span class="m m--{{lower .Method}}">{{.Method}}</span>{{.Text}}</a>{{end}}</div>{{end}}
        {{template "fields" .Fields}}
      </article>
      {{end}}
    </section>
    {{end}}

    {{if .Orphans}}
    <section class="gr"><div class="orphans"><span class="lbl">Tests of nothing here</span>{{range .Orphans}}<code title="{{.Where}}">{{.Test}}</code>{{end}}</div></section>
    {{end}}
  </main>

  <aside class="sp__toc" aria-label="On this page">
    <p class="toc__h">On this page</p>
    {{range .TOC}}
    <div class="toc__g">
      <a class="toc__gt" href="#{{.Anchor}}">{{.Title}}</a>
      {{range .Links}}<a class="toc__l" href="#{{.Anchor}}">{{if .Method}}<span class="m m--{{lower .Method}}">{{.Method}}</span>{{end}}<span>{{.Text}}</span></a>{{end}}
    </div>
    {{end}}
  </aside>
</div>

{{define "mark"}}{{if .Tested}}<span class="mk mk--ok" title="{{.Test}} · {{.Where}}" aria-label="Tested"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3.5 8.5l3 3 6-7" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg></span>{{else}}<span class="mk mk--no" title="No test yet">untested</span>{{end}}{{end}}

{{define "drift"}}{{if .Checked}}{{if .OK}}<span class="drift drift--ok" title="Its fields are those of protocol.{{.Type}}">matches the code</span>{{else}}<span class="drift drift--err">differs from protocol.{{.Type}}{{if .Missing}}: the spec lacks {{range $i, $f := .Missing}}{{if $i}}, {{end}}{{$f}}{{end}}{{end}}{{if .Extra}}{{if .Missing}};{{else}}:{{end}} the code lacks {{range $i, $f := .Extra}}{{if $i}}, {{end}}{{$f}}{{end}}{{end}}</span>{{end}}{{end}}{{end}}

{{define "fields"}}<div class="fields">{{range .}}<div class="f"><div class="f__n"><code>{{.Name}}</code>{{if .Optional}}<span class="opt">optional</span>{{end}}</div><code class="f__t">{{.Type}}</code><div class="f__m">{{.Meaning}}</div></div>{{end}}</div>{{end}}

{{define "behaviour"}}<div class="bh" id="{{.Anchor}}"><div class="bh__main"><div class="bh__t">{{.Title}}</div>{{if .Body}}<div class="bh__b md">{{.Body}}</div>{{end}}</div>{{template "mark" .Proof}}</div>{{end}}
</body>
</html>
`

const markSVG = `<svg viewBox="529.51 521.98 143.41 155.68" aria-hidden="true"><path fill="currentColor" fill-rule="evenodd" d="M595.73 521.98 L529.51 668.68 L548.65 677.32 L551.48 671.05 L553.10 668.33 L554.95 665.49 L556.12 663.83 L557.33 662.19 L558.57 660.59 L559.86 659.02 L561.19 657.48 L562.55 655.97 L564.90 653.54 L566.36 652.13 L567.86 650.75 L569.39 649.41 L570.95 648.11 L572.54 646.85 L574.16 645.63 L576.94 643.68 L578.64 642.57 L580.37 641.50 L583.30 639.82 L586.31 638.26 L588.14 637.38 L589.99 636.55 L591.87 635.77 L594.40 634.79 L596.95 633.90 L598.89 633.29 L601.50 632.55 L603.47 632.05 L605.45 631.61 L608.11 631.08 L610.11 630.75 L612.79 630.38 L614.81 630.17 L617.52 629.95 L619.54 629.86 L622.25 629.80 L624.96 629.84 L626.99 629.92 L629.02 630.06 L631.71 630.32 L634.40 630.66 L636.41 630.98 L639.07 631.49 L641.05 631.92 L643.03 632.41 L645.64 633.13 L648.22 633.93 L650.14 634.60 L652.68 635.55 L654.56 636.32 L656.42 637.14 L658.87 638.30 L661.27 639.55 L663.09 640.55 L672.91 623.13 L670.70 621.91 L668.46 620.74 L666.19 619.63 L663.20 618.27 L660.87 617.29 L658.51 616.36 L656.14 615.50 L653.74 614.70 L651.32 613.95 L648.81 613.25 L646.36 612.62 L643.89 612.06 L641.41 611.56 L638.92 611.13 L636.42 610.75 L633.81 610.43ZM595.27 574.02 L610.96 610.46 L608.70 610.75 L606.20 611.12 L603.71 611.56 L601.23 612.05 L598.77 612.61 L596.31 613.24 L593.88 613.92 L591.54 614.63 L589.14 615.43 L586.77 616.29 L584.41 617.21 L582.08 618.18 L579.77 619.22 L577.49 620.31 L575.24 621.45 L573.42 622.43ZM650.26 648.63 L647.36 647.43 L645.76 646.83 L644.14 646.28 L642.51 645.76 L640.87 645.29 L638.11 644.59 L636.44 644.22 L634.77 643.89 L633.08 643.61 L631.39 643.37 L629.69 643.17 L627.99 643.02 L624.90 642.84 L639.89 677.65 L659.18 669.35Z"/></svg>`
